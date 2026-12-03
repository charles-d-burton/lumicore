package aqara

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultBaseURL      = "https://rpc-ger.aqara.com/app/v1.0/lumi/"
	DefaultTimeout      = 20 * time.Second
	RefreshMargin       = 3 * 24 * time.Hour
	ViewHeartbeatPeriod = 60 * time.Second
	PushSocketPath      = "push/ws/aqarahome"
	ViewID              = "control"
	ViewVersion         = "1.8"
	CodeOK              = 0
	CodeInvalidSign     = 106
	CodeTokenExpired    = 108
	CodeDeviceDeleted   = 706
	CodeNoPermission    = 755
	CodeAccountUnknown  = 810

	RIDSensitivity      = "14.1.85"
	RIDApproachDistance = "14.47.85"
	RIDAIMode           = "4.72.85"
	RIDAILearning       = "4.66.85"
	RIDPositions        = "4.22.700"
	RIDViewHeartbeat    = "4.22.85"
)

var WritableRIDs = map[string][]string{
	RIDSensitivity:      {"1", "2", "3"},
	RIDApproachDistance: {"0", "1", "2"},
	RIDAIMode:           {"0", "1"},
	RIDAILearning:       {"1"},
}

var StaticHeaders = map[string]string{
	"User-Agent":  "okhttp/4.12.0",
	"Lang":        "en",
	"App-Version": "6.4.3",
	"Phone-Model": "Pixel 8##Mobile",
	"Sys-Type":    "1",
	"Sys-Version": "15",
	"Clientid":    "",
}

const LoginPubKeyPEM = "-----BEGIN PUBLIC KEY-----\n" +
	"MIGfMA0GCSqGSIb3DQEBAQUAA4GNADCBiQKBgQCG46slB57013JJs4Vvj5cVyMpR\n" +
	"9b+B2F+YJU6qhBEYbiEmIdWpFPpOuBikDs2FcPS19MiWq1IrmxJtkICGurqImRUt\n" +
	"4lP688IWlEmqHfSxSRf2+aH0cH8VWZ2OaZn5DWSIHIPBF2kxM71q8stmoYiV0oZs\n" +
	"rZzBHsMuBwA4LQdxBwIDAQAB\n" +
	"-----END PUBLIC KEY-----\n"

type APIError struct {
	Endpoint string
	Code     int
	HasCode  bool
	Message  string
}

func (e *APIError) Error() string {
	if e.HasCode {
		return fmt.Sprintf("%s: code=%d %s", e.Endpoint, e.Code, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.Endpoint, e.Message)
}

var ErrAuth = errors.New("aqara authentication required")

type AuthError struct{ APIError }

func (e *AuthError) Unwrap() error { return ErrAuth }

func IsNotOnAccount(err error) bool {
	var ae *APIError
	if errors.As(err, &ae) && ae.HasCode {
		return ae.Code == CodeDeviceDeleted || ae.Code == CodeNoPermission
	}
	return false
}

func DIDFromSerial(serial string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(serial))
	if len(s) != 12 {
		return "", fmt.Errorf("invalid Aqara serial %q: expected 12 hex characters", serial)
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return "", fmt.Errorf("invalid Aqara serial %q: non-hex character", serial)
		}
	}
	return "lumi1." + s, nil
}

func Sign(appID, appKey, nonce, timeMS string, token *string, payload string) string {
	parts := []string{"Appid=" + appID, "Nonce=" + nonce, "Time=" + timeMS}
	if token != nil {
		parts = append(parts, "Token="+*token)
	}
	parts = append(parts, payload, appKey)
	sum := md5.Sum([]byte(strings.Join(parts, "&")))
	return hex.EncodeToString(sum[:])
}

func JWTExpiry(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return time.Time{}, false
	}
	exp, ok := toFloat64(claims["exp"])
	if !ok || exp <= 0 {
		return time.Time{}, false
	}
	if exp > 1e12 {
		exp /= 1000.0
	}
	sec := int64(exp)
	nsec := int64((exp - float64(sec)) * 1e9)
	return time.Unix(sec, nsec), true
}

func EncryptPassword(password string) (string, error) {
	block, _ := pem.Decode([]byte(LoginPubKeyPEM))
	if block == nil {
		return "", errors.New("failed to decode Aqara RSA public key PEM")
	}
	pubAny, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return "", fmt.Errorf("parse Aqara RSA public key: %w", err)
	}
	pub, ok := pubAny.(*rsa.PublicKey)
	if !ok {
		return "", errors.New("Aqara public key is not RSA")
	}
	digest := md5.Sum([]byte(password))
	hexDigest := hex.EncodeToString(digest[:])
	enc, err := rsa.EncryptPKCS1v15(rand.Reader, pub, []byte(hexDigest))
	if err != nil {
		return "", fmt.Errorf("encrypt password: %w", err)
	}
	return base64.StdEncoding.EncodeToString(enc), nil
}

type Client struct {
	store           *SessionStore
	extraIdentities []AppIdentity
	baseURLOverride string
	httpClient      *http.Client
	clock           func() time.Time
	cloudMu         sync.Mutex
}

type ClientOption func(*Client)

func WithHTTPClient(hc *http.Client) ClientOption { return func(c *Client) { c.httpClient = hc } }
func WithClock(fn func() time.Time) ClientOption  { return func(c *Client) { c.clock = fn } }
func WithBaseURL(u string) ClientOption           { return func(c *Client) { c.baseURLOverride = u } }
func WithExtraIdentities(ids []AppIdentity) ClientOption {
	return func(c *Client) { c.extraIdentities = append([]AppIdentity(nil), ids...) }
}

func NewClient(store *SessionStore, opts ...ClientOption) *Client {
	c := &Client{
		store: store,
		clock: time.Now,
		httpClient: &http.Client{
			Timeout: DefaultTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

type SessionStatus struct {
	SignedIn  bool       `json:"signed_in"`
	Account   string     `json:"account,omitempty"`
	Country   string     `json:"country,omitempty"`
	Area      string     `json:"area,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

func (c *Client) Status() SessionStatus {
	s, err := c.store.Load()
	if err != nil || !s.Valid() {
		return SessionStatus{SignedIn: false}
	}
	st := SessionStatus{SignedIn: true, Account: s.Account, Country: s.Country, Area: s.Area}
	if exp, ok := JWTExpiry(s.Token); ok {
		st.ExpiresAt = &exp
	}
	return st
}

func (c *Client) Login(ctx context.Context, account, password, country string) (SessionStatus, error) {
	c.cloudMu.Lock()
	defer c.cloudMu.Unlock()

	acct := strings.TrimSpace(account)
	if acct == "" || password == "" {
		return SessionStatus{}, errors.New("account and password are required")
	}
	prev, _ := c.store.Load()
	chosenCountry := strings.TrimSpace(country)
	if chosenCountry == "" && prev != nil {
		chosenCountry = prev.Country
	}
	region, err := RegionFor(chosenCountry)
	if err != nil {
		return SessionStatus{}, err
	}
	encPass, err := EncryptPassword(password)
	if err != nil {
		return SessionStatus{}, err
	}

	phoneID := ""
	if prev != nil && prev.PhoneID != "" {
		phoneID = prev.PhoneID
	} else {
		phoneID = strings.ToUpper(newUUIDv4())
	}

	headers := make(map[string]string, len(StaticHeaders)+2)
	for k, v := range StaticHeaders {
		headers[k] = v
	}
	if prev != nil {
		for k, v := range prev.Headers {
			headers[k] = v
		}
	}
	headers["Cuty"] = region.Country
	headers["Area"] = region.Area

	bodyBytes, err := json.Marshal(map[string]any{
		"account":     acct,
		"encryptType": 2,
		"password":    encPass,
	})
	if err != nil {
		return SessionStatus{}, err
	}

	var candidates []AppIdentity
	if id, ok := IdentityFor(region.Area); ok {
		candidates = append(candidates, id)
	}
	for _, extra := range c.extraIdentities {
		if extra.AppID != "" && extra.AppKey != "" && !slices.Contains(candidates, extra) {
			candidates = append(candidates, extra)
		}
	}
	if len(candidates) == 0 {
		return SessionStatus{}, fmt.Errorf("no app identity available for region %s", region.Area)
	}

	var rawResult json.RawMessage
	var used Session
	signed := false
	for _, cand := range candidates {
		sess := Session{
			PhoneID: phoneID, Headers: headers, Country: region.Country,
			Area: region.Area, Host: region.Host, AppID: cand.AppID, AppKey: cand.AppKey,
		}
		res, callErr := c.sendLocked(ctx, http.MethodPost, "user/login", string(bodyBytes), &sess, nil, nil)
		if callErr != nil {
			var ae *APIError
			if errors.As(callErr, &ae) && ae.HasCode && ae.Code == CodeInvalidSign {
				continue
			}
			return SessionStatus{}, callErr
		}
		rawResult = res
		used = sess
		signed = true
		break
	}
	if !signed {
		return SessionStatus{}, &APIError{
			Endpoint: "user/login", Code: CodeInvalidSign, HasCode: true,
			Message: fmt.Sprintf("no configured app identity accepted in region %s", region.Area),
		}
	}

	var loginResp struct {
		UserID string `json:"userId"`
		Token  string `json:"token"`
	}
	if err := json.Unmarshal(rawResult, &loginResp); err != nil || loginResp.Token == "" || loginResp.UserID == "" {
		return SessionStatus{}, &AuthError{APIError: APIError{Endpoint: "user/login", Message: "answer carried no session"}}
	}

	now := float64(c.clock().UnixNano()) / 1e9
	used.UserID = loginResp.UserID
	used.Token = loginResp.Token
	used.Account = acct
	used.CreatedAt = now
	used.RefreshedAt = now
	if err := c.store.Save(&used); err != nil {
		return SessionStatus{}, err
	}
	st := SessionStatus{SignedIn: true, Account: used.Account, Country: used.Country, Area: used.Area}
	if exp, ok := JWTExpiry(used.Token); ok {
		st.ExpiresAt = &exp
	}
	return st, nil
}

func (c *Client) Logout() error {
	c.cloudMu.Lock()
	defer c.cloudMu.Unlock()
	prev, err := c.store.Load()
	if err != nil || prev == nil {
		return err
	}
	kept := &Session{
		PhoneID: prev.PhoneID, Headers: prev.Headers, Account: prev.Account,
		Country: prev.Country, Area: prev.Area, Host: prev.Host,
		AppID: prev.AppID, AppKey: prev.AppKey,
	}
	return c.store.Save(kept)
}

func (c *Client) EnsureFresh(ctx context.Context, margin time.Duration) (bool, error) {
	c.cloudMu.Lock()
	defer c.cloudMu.Unlock()
	sess, err := c.requireSessionLocked()
	if err != nil {
		return false, err
	}
	exp, ok := JWTExpiry(sess.Token)
	if ok && exp.Sub(c.clock()) >= margin {
		return false, nil
	}
	if _, err := c.refreshTokenLocked(ctx, sess); err != nil {
		return false, err
	}
	return true, nil
}

func (c *Client) RefreshToken(ctx context.Context) (time.Time, error) {
	c.cloudMu.Lock()
	defer c.cloudMu.Unlock()
	sess, err := c.requireSessionLocked()
	if err != nil {
		return time.Time{}, err
	}
	return c.refreshTokenLocked(ctx, sess)
}

func (c *Client) refreshTokenLocked(ctx context.Context, sess *Session) (time.Time, error) {
	res, err := c.sendLocked(ctx, http.MethodPost, "user/refresh-token", "{}", sess, &sess.Token, nil)
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.HasCode && ae.Code == CodeTokenExpired {
			return time.Time{}, &AuthError{APIError: *ae}
		}
		return time.Time{}, err
	}
	var resp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(res, &resp); err != nil || strings.Count(resp.Token, ".") != 2 {
		return time.Time{}, &AuthError{APIError: APIError{Endpoint: "user/refresh-token", Message: "answer carried no token"}}
	}
	updated := sess.Clone()
	updated.Token = resp.Token
	updated.RefreshedAt = float64(c.clock().UnixNano()) / 1e9
	if err := c.store.Save(updated); err != nil {
		return time.Time{}, err
	}
	exp, _ := JWTExpiry(resp.Token)
	return exp, nil
}

// QueryRIDs fetches string values for any Aqara resource IDs of any lumi1.* device.
func (c *Client) QueryRIDs(ctx context.Context, did string, rids []string) (map[string]string, error) {
	body, err := json.Marshal(map[string]any{
		"data": []map[string]any{{"options": rids, "subjectId": did}},
	})
	if err != nil {
		return nil, err
	}
	raw, err := c.call(ctx, http.MethodPost, "res/query/by/resourceId", string(body), nil)
	if err != nil {
		return nil, err
	}
	var items []struct {
		SubjectID  string `json:"subjectId"`
		ResourceID string `json:"resourceId"`
		Value      any    `json:"value"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("decode query_rids: %w", err)
	}
	out := make(map[string]string, len(items))
	for _, it := range items {
		if it.SubjectID == did && it.ResourceID != "" && it.Value != nil {
			out[it.ResourceID] = fmt.Sprint(it.Value)
		}
	}
	return out, nil
}

// WriteRID writes one validated string value to a known FP2 writable resource ID.
func (c *Client) WriteRID(ctx context.Context, did, rid, value string) error {
	allowed, ok := WritableRIDs[rid]
	if !ok {
		return fmt.Errorf("rid %q is not writable", rid)
	}
	if !slices.Contains(allowed, value) {
		return fmt.Errorf("value %q not allowed for rid %q", value, rid)
	}
	return c.WriteResourceString(ctx, did, rid, value)
}

// WriteResourceString writes an arbitrary string-encoded resource value (for device drivers implementing their own validation).
func (c *Client) WriteResourceString(ctx context.Context, did, rid, value string) error {
	body, err := json.Marshal(map[string]any{
		"subjectId": did,
		"data":      map[string]string{rid: value},
	})
	if err != nil {
		return err
	}
	_, err = c.call(ctx, http.MethodPost, "res/write", string(body), nil)
	return err
}

// CallEndpoint allows device drivers to invoke any signed Aqara app/v1.0/lumi/ endpoint cleanly.
func (c *Client) CallEndpoint(ctx context.Context, method, endpoint, payload string, extraHeaders map[string]string) (json.RawMessage, error) {
	return c.call(ctx, method, endpoint, payload, extraHeaders)
}

func (c *Client) ListZones(ctx context.Context, did string) ([]Zone, error) {
	qs := url.Values{"deviceId": {did}}.Encode()
	raw, err := c.call(ctx, http.MethodGet, "devex/radar/range/list", qs, nil)
	if err != nil {
		return nil, err
	}
	var zones []Zone
	if err := json.Unmarshal(raw, &zones); err != nil {
		return nil, fmt.Errorf("decode zones: %w", err)
	}
	return zones, nil
}

func (c *Client) SetZone(ctx context.Context, did string, z Zone, isNew bool) error {
	if err := ValidateZone(z, did, isNew); err != nil {
		return err
	}
	body, err := json.Marshal(WireZone(z, isNew))
	if err != nil {
		return err
	}
	_, err = c.call(ctx, http.MethodPost, "devex/radar/range/set", string(body), nil)
	return err
}

func (c *Client) DeleteZones(ctx context.Context, did string, rangeIDs []int) error {
	if len(rangeIDs) == 0 {
		return errors.New("rangeIDs must not be empty")
	}
	for _, id := range rangeIDs {
		if id <= 0 {
			return fmt.Errorf("invalid rangeId %d", id)
		}
	}
	body, err := json.Marshal(map[string]any{"deviceId": did, "rangeIdList": rangeIDs})
	if err != nil {
		return err
	}
	_, err = c.call(ctx, http.MethodPost, "devex/radar/range/del", string(body), nil)
	return err
}

func (c *Client) PushSocketConfig() (wsURL string, headers http.Header, err error) {
	c.cloudMu.Lock()
	defer c.cloudMu.Unlock()
	sess, err := c.requireSessionLocked()
	if err != nil {
		return "", nil, err
	}
	hdrMap, err := c.buildHeadersLocked(sess, &sess.Token, "")
	if err != nil {
		return "", nil, err
	}
	if sess.Area == "CN" {
		pair, err := c.identityLocked(sess)
		if err != nil {
			return "", nil, err
		}
		sum := md5.Sum([]byte(fmt.Sprintf("Appid=%s&Nonce=%s&Time=%s&Token=%s&%s",
			pair.AppID, hdrMap["Nonce"], hdrMap["Time"], sess.Token, pair.AppKey)))
		hdrMap["Sign"] = hex.EncodeToString(sum[:])
	}
	h := make(http.Header, len(hdrMap))
	for k, v := range hdrMap {
		h.Set(k, v)
	}
	h.Del("UserId")
	h.Del("Content-Type")
	base := c.baseURLLocked(sess)
	switch {
	case strings.HasPrefix(base, "https://"):
		wsURL = "wss://" + strings.TrimPrefix(base, "https://") + PushSocketPath
	case strings.HasPrefix(base, "http://"):
		wsURL = "ws://" + strings.TrimPrefix(base, "http://") + PushSocketPath
	default:
		wsURL = base + PushSocketPath
	}
	return wsURL, h, nil
}

func (c *Client) ViewSubscribe(ctx context.Context, did, clientID string) error {
	return c.viewOp(ctx, "app/view/subscribe", did, clientID)
}

func (c *Client) ViewUnsubscribe(ctx context.Context, did, clientID string) error {
	return c.viewOp(ctx, "app/view/unsubscribe", did, clientID)
}

func (c *Client) ViewHeartbeat(ctx context.Context, did string) error {
	body, err := json.Marshal(map[string]any{"subjectId": did, "data": map[string]int{RIDViewHeartbeat: 1}})
	if err != nil {
		return err
	}
	_, err = c.call(ctx, http.MethodPost, "res/write", string(body), nil)
	return err
}

func (c *Client) viewOp(ctx context.Context, endpoint, did, clientID string) error {
	if clientID == "" {
		return errors.New("push socket clientID is required")
	}
	body, err := json.Marshal(map[string]any{"subjectId": did, "viewId": ViewID, "version": ViewVersion})
	if err != nil {
		return err
	}
	_, err = c.call(ctx, http.MethodPost, endpoint, string(body), map[string]string{"Clientid": clientID})
	return err
}

func (c *Client) call(ctx context.Context, method, endpoint, payload string, extraHeaders map[string]string) (json.RawMessage, error) {
	c.cloudMu.Lock()
	defer c.cloudMu.Unlock()

	sess, err := c.requireSessionLocked()
	if err != nil {
		return nil, err
	}
	res, err := c.sendLocked(ctx, method, endpoint, payload, sess, &sess.Token, extraHeaders)
	if err == nil {
		return res, nil
	}
	var ae *APIError
	if !errors.As(err, &ae) || !ae.HasCode || ae.Code != CodeTokenExpired {
		return nil, err
	}
	if _, rerr := c.refreshTokenLocked(ctx, sess); rerr != nil {
		return nil, rerr
	}
	fresh, err := c.requireSessionLocked()
	if err != nil {
		return nil, err
	}
	res, err = c.sendLocked(ctx, method, endpoint, payload, fresh, &fresh.Token, extraHeaders)
	if err != nil {
		var ae2 *APIError
		if errors.As(err, &ae2) && ae2.HasCode && ae2.Code == CodeTokenExpired {
			return nil, &AuthError{APIError: *ae2}
		}
		return nil, err
	}
	return res, nil
}

func (c *Client) requireSessionLocked() (*Session, error) {
	s, err := c.store.Load()
	if err != nil {
		return nil, &AuthError{APIError: APIError{Endpoint: "session", Message: err.Error()}}
	}
	if !s.Valid() {
		return nil, &AuthError{APIError: APIError{Endpoint: "session", Message: "not signed in"}}
	}
	return s, nil
}

func (c *Client) baseURLLocked(sess *Session) string {
	if c.baseURLOverride != "" {
		if strings.HasSuffix(c.baseURLOverride, "/") {
			return c.baseURLOverride
		}
		return c.baseURLOverride + "/"
	}
	if sess != nil && sess.Host != "" {
		return strings.TrimRight(sess.Host, "/") + "/app/v1.0/lumi/"
	}
	return DefaultBaseURL
}

func (c *Client) identityLocked(sess *Session) (AppIdentity, error) {
	if sess != nil && sess.AppID != "" && sess.AppKey != "" {
		return AppIdentity{AppID: sess.AppID, AppKey: sess.AppKey}, nil
	}
	area := "EU"
	if sess != nil && sess.Area != "" {
		area = sess.Area
	}
	if id, ok := IdentityFor(area); ok {
		return id, nil
	}
	if len(c.extraIdentities) > 0 {
		return c.extraIdentities[0], nil
	}
	return AppIdentity{}, fmt.Errorf("no app identity for region %s", area)
}

func (c *Client) buildHeadersLocked(sess *Session, token *string, payload string) (map[string]string, error) {
	pair, err := c.identityLocked(sess)
	if err != nil {
		return nil, err
	}
	nonce := randomHex(16)
	if token == nil {
		nonce = strings.ToUpper(nonce)
	}
	nowMS := strconv.FormatInt(c.clock().UnixMilli(), 10)
	h := make(map[string]string, len(StaticHeaders)+10)
	for k, v := range StaticHeaders {
		h[http.CanonicalHeaderKey(k)] = v
	}
	if sess != nil {
		for k, v := range sess.Headers {
			h[http.CanonicalHeaderKey(k)] = v
		}
		h[http.CanonicalHeaderKey("PhoneId")] = sess.PhoneID
	}
	h[http.CanonicalHeaderKey("Appid")] = pair.AppID
	h[http.CanonicalHeaderKey("Nonce")] = nonce
	h[http.CanonicalHeaderKey("Time")] = nowMS
	h[http.CanonicalHeaderKey("Sign")] = Sign(pair.AppID, pair.AppKey, nonce, nowMS, token, payload)
	h[http.CanonicalHeaderKey("Content-Type")] = "application/json; charset=utf-8"
	if token != nil {
		h[http.CanonicalHeaderKey("Token")] = *token
		h[http.CanonicalHeaderKey("UserId")] = sess.UserID
	}
	return h, nil
}

func (c *Client) sendLocked(ctx context.Context, method, endpoint, payload string, sess *Session, token *string, extra map[string]string) (json.RawMessage, error) {
	hdrs, err := c.buildHeadersLocked(sess, token, payload)
	if err != nil {
		return nil, err
	}
	reqURL := c.baseURLLocked(sess) + endpoint
	var bodyReader io.Reader
	if method == http.MethodGet {
		if payload != "" {
			reqURL += "?" + payload
		}
	} else {
		bodyReader = bytes.NewBufferString(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, reqURL, bodyReader)
	if err != nil {
		return nil, &APIError{Endpoint: endpoint, Message: err.Error()}
	}
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, &APIError{Endpoint: endpoint, Message: fmt.Sprintf("transport: %v", err)}
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, &APIError{Endpoint: endpoint, Message: fmt.Sprintf("read body: %v", err)}
	}
	var env struct {
		Code    *int            `json:"code"`
		Message string          `json:"message"`
		Result  json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.Code == nil {
		return nil, &APIError{
			Endpoint: endpoint,
			Message:  fmt.Sprintf("http %d, invalid JSON (%d bytes)", resp.StatusCode, len(raw)),
		}
	}
	if *env.Code != CodeOK {
		return nil, &APIError{Endpoint: endpoint, Code: *env.Code, HasCode: true, Message: env.Message}
	}
	return env.Result, nil
}

func randomHex(numBytes int) string {
	b := make([]byte, numBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func newUUIDv4() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
