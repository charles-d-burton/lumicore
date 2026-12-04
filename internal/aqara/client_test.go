package aqara_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
)

func makeTestJWT(exp time.Time) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	pay, _ := json.Marshal(map[string]any{"exp": exp.Unix()})
	body := base64.RawURLEncoding.EncodeToString(pay)
	return hdr + "." + body + ".sig"
}

func TestHelpersAndZones(t *testing.T) {
	did, err := aqara.DIDFromSerial("54EF44A1B2C3")
	if err != nil || did != "lumi1.54ef44a1b2c3" {
		t.Fatalf("unexpected DID: %q err=%v", did, err)
	}
	if _, err := aqara.DIDFromSerial("short"); err == nil {
		t.Fatalf("expected error on short serial")
	}

	reg, err := aqara.RegionFor("us")
	if err != nil || reg.Area != "US" {
		t.Fatalf("unexpected US region: %+v err=%v", reg, err)
	}

	enc, err := aqara.EncryptPassword("secret123")
	if err != nil || len(enc) < 64 {
		t.Fatalf("EncryptPassword failed: len=%d err=%v", len(enc), err)
	}

	tok := "abc"
	sig1 := aqara.Sign("app", "key", "nonce", "1000", &tok, "{}")
	sig2 := aqara.Sign("app", "key", "nonce", "1000", nil, "{}")
	if len(sig1) != 32 || sig1 == sig2 {
		t.Fatalf("unexpected signatures: %q vs %q", sig1, sig2)
	}

	exp := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	gotExp, ok := aqara.JWTExpiry(makeTestJWT(exp))
	if !ok || !gotExp.Equal(exp) {
		t.Fatalf("JWTExpiry mismatch: got %v (ok=%v) want %v", gotExp, ok, exp)
	}

	// Grid coordinate math: x=0, y=0 -> col=8, row=0 -> block 9
	col, row := aqara.ToGrid(0, 0)
	if col != 8 || row != 0 || aqara.BlockAt(col, row) != 9 {
		t.Fatalf("unexpected grid transform: col=%v row=%v block=%d", col, row, aqara.BlockAt(col, row))
	}

	zm := aqara.BuildZoneMap([]aqara.Zone{
		{DeviceID: did, Name: "Desk", RegionType: aqara.RegionDetection, BlockList: []int{9}, Sensitivity: 2},
		{DeviceID: did, Name: "Fan", RegionType: aqara.RegionInterference, BlockList: []int{10}},
		{DeviceID: did, Name: "Wall", RegionType: aqara.RegionEdge, BlockList: []int{11}},
	})
	if zm.IsMasked(8.2, 0.2) {
		t.Fatalf("detection block 9 should not be masked")
	}
	if !zm.IsMasked(9.2, 0.2) || !zm.IsMasked(10.2, 0.2) {
		t.Fatalf("interference/edge blocks should be masked")
	}
	if dz := zm.DetectionZonesAt(8.2, 0.2); len(dz) != 1 || dz[0].Name != "Desk" {
		t.Fatalf("expected Desk zone at block 9, got %+v", dz)
	}

	// ParseLiveTargets skips state != "1"
	targets := aqara.ParseLiveTargets(`[{"id":1,"state":"1","targetType":0,"x":0,"y":50,"rangeId":3},{"id":2,"state":"0","targetType":0,"x":100,"y":100}]`)
	if len(targets) != 1 || targets[0].ID != 1 || targets[0].Col != 8 || targets[0].Row != 1 {
		t.Fatalf("unexpected parsed targets: %+v", targets)
	}

	// Backup write & list
	bDir := filepath.Join(t.TempDir(), "backups")
	name, err := aqara.WriteBackup(bDir, zm.Zones, time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC), "test")
	if err != nil {
		t.Fatalf("WriteBackup failed: %v", err)
	}
	listed, err := aqara.ListBackups(bDir, 10)
	if err != nil || len(listed) != 1 || listed[0] != name {
		t.Fatalf("ListBackups mismatch: %v err=%v", listed, err)
	}
}

func TestLoginSessionPermissionsPhoneIDReuseAndCode108Refresh(t *testing.T) {
	var queryCalls atomic.Int32
	var refreshCalls atomic.Int32
	var seenPhoneIDs []string
	var lastWriteBody map[string]any

	tok1 := makeTestJWT(time.Now().Add(24 * time.Hour))
	tok2 := makeTestJWT(time.Now().Add(10 * 24 * time.Hour))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user/login":
			seenPhoneIDs = append(seenPhoneIDs, r.Header.Get("PhoneId"))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":   0,
				"result": map[string]any{"userId": "u1", "token": tok1},
			})
		case "/user/refresh-token":
			refreshCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":   0,
				"result": map[string]any{"token": tok2},
			})
		case "/res/query/by/resourceId":
			n := queryCalls.Add(1)
			if n == 1 {
				// First call triggers token expired -> single refresh + retry
				_ = json.NewEncoder(w).Encode(map[string]any{"code": aqara.CodeTokenExpired, "message": "expired"})
				return
			}
			if r.Header.Get("Token") != tok2 {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": aqara.CodeTokenExpired, "message": "wrong token"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"result": []map[string]any{
					{"subjectId": "lumi1.54ef44a1b2c3", "resourceId": aqara.RIDSensitivity, "value": "2"},
				},
			})
		case "/res/write":
			_ = json.NewDecoder(r.Body).Decode(&lastWriteBody)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "result": map[string]any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sessPath := filepath.Join(t.TempDir(), "session.json")
	store := aqara.NewSessionStore(sessPath)
	client := aqara.NewClient(store, aqara.WithBaseURL(srv.URL+"/"))

	ctx := context.Background()
	st, err := client.Login(ctx, "user@example.com", "pw", "US")
	if err != nil || !st.SignedIn {
		t.Fatalf("Login failed: %+v err=%v", st, err)
	}

	fi, err := os.Stat(sessPath)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 session file perms, got %v err=%v", fi.Mode().Perm(), err)
	}

	// Logout keeps PhoneID; second login reuses it.
	if err := client.Logout(); err != nil {
		t.Fatalf("Logout failed: %v", err)
	}
	if client.Status().SignedIn {
		t.Fatalf("expected signed_in=false after logout")
	}
	if _, err := client.Login(ctx, "user@example.com", "pw", "US"); err != nil {
		t.Fatalf("re-login failed: %v", err)
	}
	if len(seenPhoneIDs) != 2 || seenPhoneIDs[0] == "" || seenPhoneIDs[0] != seenPhoneIDs[1] {
		t.Fatalf("expected PhoneId reuse across logout/login, got %v", seenPhoneIDs)
	}

	// QueryRIDs hits 108 once -> refreshes token once -> retries & succeeds.
	vals, err := client.QueryRIDs(ctx, "lumi1.54ef44a1b2c3", []string{aqara.RIDSensitivity})
	if err != nil || vals[aqara.RIDSensitivity] != "2" {
		t.Fatalf("QueryRIDs after 108 retry failed: vals=%v err=%v", vals, err)
	}
	if refreshCalls.Load() != 1 || queryCalls.Load() != 2 {
		t.Fatalf("expected 1 refresh and 2 queries, got refresh=%d query=%d", refreshCalls.Load(), queryCalls.Load())
	}

	// WriteRID must send JSON string values and reject invalid values.
	if err := client.WriteRID(ctx, "lumi1.54ef44a1b2c3", aqara.RIDSensitivity, "3"); err != nil {
		t.Fatalf("WriteRID failed: %v", err)
	}
	dataMap, _ := lastWriteBody["data"].(map[string]any)
	if v, ok := dataMap[aqara.RIDSensitivity].(string); !ok || v != "3" {
		t.Fatalf("expected string value '3' in res/write, got %#v", lastWriteBody)
	}
	if err := client.WriteRID(ctx, "lumi1.54ef44a1b2c3", aqara.RIDSensitivity, "99"); err == nil {
		t.Fatalf("expected invalid sensitivity value to fail")
	}
}

func TestCode108HardFailsAfterSingleRetry(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user/refresh-token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":   0,
				"result": map[string]any{"token": makeTestJWT(time.Now().Add(time.Hour))},
			})
		default:
			attempts.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": aqara.CodeTokenExpired, "message": "still expired"})
		}
	}))
	defer srv.Close()

	store := aqara.NewSessionStore(filepath.Join(t.TempDir(), "session.json"))
	_ = store.Save(&aqara.Session{
		UserID: "u1", Token: makeTestJWT(time.Now().Add(time.Hour)),
		PhoneID: "P1", Area: "US", Country: "US", AppID: "a", AppKey: "k",
	})
	client := aqara.NewClient(store, aqara.WithBaseURL(srv.URL+"/"))

	_, err := client.QueryRIDs(context.Background(), "lumi1.54ef44a1b2c3", []string{aqara.RIDSensitivity})
	if !errors.Is(err, aqara.ErrAuth) {
		t.Fatalf("expected ErrAuth after failed single retry, got %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("expected exactly 2 attempts (initial + 1 retry), got %d", attempts.Load())
	}
}

func TestValidateZoneWireZoneAndParseArrayTargets(t *testing.T) {
	did := "lumi1.54ef44a1b2c3"
	valid := aqara.Zone{
		DeviceID:    did,
		Name:        "Desk",
		RegionType:  aqara.RegionDetection,
		ColorID:     1,
		Sensitivity: 2,
		TagID:       "t1",
		TagName:     "Desk",
		BlockList:   []int{1, 2},
	}
	if err := aqara.ValidateZone(valid, did, true); err != nil {
		t.Fatalf("expected valid new zone, got %v", err)
	}
	wireNew := aqara.WireZone(valid, true)
	if _, hasRange := wireNew["rangeId"]; hasRange {
		t.Fatalf("new WireZone should omit rangeId: %+v", wireNew)
	}
	valid.RangeID = 4
	if err := aqara.ValidateZone(valid, did, false); err != nil {
		t.Fatalf("expected valid edit zone, got %v", err)
	}
	wireEdit := aqara.WireZone(valid, false)
	if wireEdit["rangeId"] != 4 || wireEdit["sensitivity"] != 2 {
		t.Fatalf("unexpected edit WireZone: %+v", wireEdit)
	}

	invalidCases := []struct {
		name  string
		z     aqara.Zone
		isNew bool
	}{
		{"new_edge", aqara.Zone{DeviceID: did, Name: "Wall", RegionType: aqara.RegionEdge, BlockList: []int{1}}, true},
		{"new_with_rangeId", aqara.Zone{DeviceID: did, RangeID: 1, Name: "A", RegionType: aqara.RegionDetection, Sensitivity: 2, BlockList: []int{1}}, true},
		{"edit_without_rangeId", aqara.Zone{DeviceID: did, Name: "A", RegionType: aqara.RegionDetection, Sensitivity: 2, BlockList: []int{1}}, false},
		{"wrong_did", aqara.Zone{DeviceID: "other", Name: "A", RegionType: aqara.RegionDetection, Sensitivity: 2, BlockList: []int{1}}, true},
		{"empty_blocks", aqara.Zone{DeviceID: did, Name: "A", RegionType: aqara.RegionDetection, Sensitivity: 2}, true},
		{"oob_block", aqara.Zone{DeviceID: did, Name: "A", RegionType: aqara.RegionDetection, Sensitivity: 2, BlockList: []int{999}}, true},
		{"dup_block", aqara.Zone{DeviceID: did, Name: "A", RegionType: aqara.RegionDetection, Sensitivity: 2, BlockList: []int{5, 5}}, true},
		{"bad_region", aqara.Zone{DeviceID: did, RangeID: 1, Name: "A", RegionType: 9, BlockList: []int{5}}, false},
		{"bad_sens", aqara.Zone{DeviceID: did, Name: "A", RegionType: aqara.RegionDetection, Sensitivity: 5, BlockList: []int{5}}, true},
		{"empty_name", aqara.Zone{DeviceID: did, Name: "   ", RegionType: aqara.RegionEntrance, BlockList: []int{5}}, true},
	}
	for _, tc := range invalidCases {
		if err := aqara.ValidateZone(tc.z, did, tc.isNew); err == nil {
			t.Fatalf("expected ValidateZone error for case %s", tc.name)
		}
	}

	// ParseLiveTargets with []any input (already JSON-decoded array)
	rawArr := []any{
		map[string]any{"id": float64(2), "state": float64(1), "targetType": float64(0), "x": float64(0), "y": float64(100), "rangeId": float64(7)},
		map[string]any{"id": float64(3), "state": "0", "targetType": float64(0), "x": float64(0), "y": float64(100)},
	}
	parsed := aqara.ParseLiveTargets(rawArr)
	if len(parsed) != 1 || parsed[0].ID != 2 || parsed[0].Row != 2 || parsed[0].RangeID == nil || *parsed[0].RangeID != 7 {
		t.Fatalf("unexpected ParseLiveTargets([]any) result: %+v", parsed)
	}
}

func TestClientZonesViewOpsRefreshAndErrors(t *testing.T) {
	did := "lumi1.54ef44a1b2c3"
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	expSoon := now.Add(30 * time.Minute)
	expFresh := now.Add(20 * 24 * time.Hour)

	var seenPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPaths = append(seenPaths, r.URL.Path)
		switch r.URL.Path {
		case "/user/refresh-token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":   0,
				"result": map[string]any{"token": makeTestJWT(expFresh)},
			})
		case "/devex/radar/range/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"result": []aqara.Zone{
					{DeviceID: did, RangeID: 1, Name: "Desk", RegionType: aqara.RegionDetection, Sensitivity: 2, BlockList: []int{9}},
				},
			})
		case "/devex/radar/range/set", "/devex/radar/range/del", "/app/view/subscribe", "/app/view/unsubscribe", "/res/write", "/custom/ping":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "result": map[string]any{"ok": true}})
		case "/not-on-account":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": aqara.CodeNoPermission, "message": "no permission"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sessPath := filepath.Join(t.TempDir(), "session.json")
	store := aqara.NewSessionStore(sessPath)
	if store.Path() != sessPath {
		t.Fatalf("unexpected SessionStore.Path: %q", store.Path())
	}
	_ = store.Save(&aqara.Session{
		UserID: "u1", Token: makeTestJWT(expSoon), PhoneID: "P1", Area: "US", Country: "US", AppID: "a", AppKey: "k",
	})
	client := aqara.NewClient(
		store,
		aqara.WithBaseURL(srv.URL+"/"),
		aqara.WithHTTPClient(srv.Client()),
		aqara.WithClock(func() time.Time { return now }),
		aqara.WithExtraIdentities([]aqara.AppIdentity{{AppID: "extra", AppKey: "ekey"}}),
	)

	ctx := context.Background()
	refreshed, err := client.EnsureFresh(ctx, 2*time.Hour)
	if err != nil || !refreshed {
		t.Fatalf("expected EnsureFresh to refresh near-expiry token, got refreshed=%v err=%v", refreshed, err)
	}
	refreshed, err = client.EnsureFresh(ctx, 2*time.Hour)
	if err != nil || refreshed {
		t.Fatalf("expected EnsureFresh to skip fresh token, got refreshed=%v err=%v", refreshed, err)
	}

	zones, err := client.ListZones(ctx, did)
	if err != nil || len(zones) != 1 {
		t.Fatalf("ListZones failed: zones=%+v err=%v", zones, err)
	}
	if err := client.SetZone(ctx, did, zones[0], false); err != nil {
		t.Fatalf("SetZone failed: %v", err)
	}
	if err := client.DeleteZones(ctx, did, []int{1}); err != nil {
		t.Fatalf("DeleteZones failed: %v", err)
	}
	if err := client.ViewSubscribe(ctx, did, "cid-1"); err != nil {
		t.Fatalf("ViewSubscribe failed: %v", err)
	}
	if err := client.ViewHeartbeat(ctx, did); err != nil {
		t.Fatalf("ViewHeartbeat failed: %v", err)
	}
	if err := client.ViewUnsubscribe(ctx, did, "cid-1"); err != nil {
		t.Fatalf("ViewUnsubscribe failed: %v", err)
	}
	wsURL, hdrs, err := client.PushSocketConfig()
	if err != nil || wsURL == "" || hdrs.Get("Token") == "" {
		t.Fatalf("PushSocketConfig failed: url=%q hdrs=%v err=%v", wsURL, hdrs, err)
	}
	if _, err := client.CallEndpoint(ctx, http.MethodPost, "custom/ping", `{"x":1}`, nil); err != nil {
		t.Fatalf("CallEndpoint failed: %v", err)
	}
	_, err = client.CallEndpoint(ctx, http.MethodPost, "not-on-account", `{}`, nil)
	if err == nil || !aqara.IsNotOnAccount(err) || err.Error() == "" {
		t.Fatalf("expected IsNotOnAccount APIError, got %v", err)
	}
}
