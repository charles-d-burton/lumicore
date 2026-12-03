package tracker

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
	"github.com/charles-d-burton/lumicore/internal/ws"
)

const (
	StatusIdle        = "idle"
	StatusWatching    = "watching"
	StatusLive        = "live"
	StatusLocal       = "local"
	StatusNoSession   = "no_session"
	StatusCloudError  = "cloud_error"
	StatusCircuitOpen = "circuit_open"
	StatusRefused     = "refused"

	ResubscribePeriod = 300 * time.Second
	SocketReadTick    = 1 * time.Second
	SocketPingPeriod  = 30 * time.Second
	ConnectTimeout    = 10 * time.Second
	RetryMinDelay     = 5 * time.Second
	RetryMaxDelay     = 60 * time.Second
)

type WSConnector func(ctx context.Context, url string, headers http.Header) (*ws.Conn, error)
type EventCallback func(snap RoomSnapshot)

type LiveTracker struct {
	cloud       *aqara.Client
	leases      *LeaseManager
	doors       *DoorLearner
	log         *slog.Logger
	clock       func() time.Time
	dial        WSConnector
	onEvent     EventCallback
	mu          sync.Mutex
	filterCfg   FilterConfig
	filters     map[string]*PersonFilter
	statuses    map[string]string
	streaming   map[string]bool
	reachable   map[string]bool
	localOnly   map[string]bool
	lastEmitAt  map[string]time.Time
	lastEmitPos map[string][]Cluster
	wakeCh      chan struct{}
	cancel      context.CancelFunc
	doneCh      chan struct{}
	resubPeriod time.Duration
	hbPeriod    time.Duration
	readTick    time.Duration
}

type LiveOption func(*LiveTracker)

func WithDoorLearner(dl *DoorLearner) LiveOption {
	return func(t *LiveTracker) {
		t.doors = dl
	}
}

func WithPeriods(resub, hb, tick time.Duration) LiveOption {
	return func(t *LiveTracker) {
		if resub > 0 {
			t.resubPeriod = resub
		}
		if hb > 0 {
			t.hbPeriod = hb
		}
		if tick > 0 {
			t.readTick = tick
		}
	}
}

func NewLiveTracker(cloud *aqara.Client, leases *LeaseManager, filterCfg FilterConfig, onEvent EventCallback, log *slog.Logger, opts ...LiveOption) *LiveTracker {
	if log == nil {
		log = slog.Default()
	}
	lt := &LiveTracker{
		cloud:       cloud,
		leases:      leases,
		log:         log,
		clock:       time.Now,
		onEvent:     onEvent,
		filterCfg:   filterCfg,
		filters:     make(map[string]*PersonFilter),
		statuses:    make(map[string]string),
		streaming:   make(map[string]bool),
		reachable:   make(map[string]bool),
		localOnly:   make(map[string]bool),
		lastEmitAt:  make(map[string]time.Time),
		lastEmitPos: make(map[string][]Cluster),
		wakeCh:      make(chan struct{}, 1),
		resubPeriod: ResubscribePeriod,
		hbPeriod:    aqara.ViewHeartbeatPeriod,
		readTick:    SocketReadTick,
		dial: func(ctx context.Context, u string, h http.Header) (*ws.Conn, error) {
			return ws.Dial(ctx, u, h, &tls.Config{MinVersion: tls.VersionTLS12})
		},
	}
	for _, opt := range opts {
		opt(lt)
	}
	return lt
}

func (t *LiveTracker) EnsureDevice(did string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.filters[did]; !ok {
		t.filters[did] = NewPersonFilter(t.filterCfg)
		t.statuses[did] = StatusIdle
		t.reachable[did] = true
	}
	if !t.localOnly[did] {
		t.leases.RegisterDevice(did)
	}
}

// EnsureLocalDevice registers a local-only 2D mmWave sensor (LD2450, Everything Presence Lite,
// Apollo MTR-1, etc.) that pushes coordinates locally without touching Aqara Cloud.
func (t *LiveTracker) EnsureLocalDevice(did string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.localOnly[did] = true
	if _, ok := t.filters[did]; !ok {
		t.filters[did] = NewPersonFilter(t.filterCfg)
	}
	t.statuses[did] = StatusLocal
	t.streaming[did] = true
	t.reachable[did] = true
}

// IngestLocalFrame ingests a real-time 2D radar frame from a local sensor (ESPHome/LD2450/HTTP/WS)
// directly into the same split-dot filter, door learner, and furniture engine without cloud calls.
func (t *LiveTracker) IngestLocalFrame(did string, targets []aqara.RawTarget) {
	t.EnsureLocalDevice(did)
	t.mu.Lock()
	f := t.filters[did]
	t.statuses[did] = StatusLocal
	t.streaming[did] = true
	t.reachable[did] = true
	t.mu.Unlock()
	if f == nil {
		return
	}
	now := t.clock()
	fastExit := false
	if t.doors != nil {
		valid := f.FilterValidTargets(targets)
		fastExit = t.doors.ObserveFrame(did, now, valid, f.EntranceBlocks())
	}
	changed := f.IngestWithDoor(now, targets, fastExit)
	curClusters := f.Snapshot(did, StatusLocal, true, true).Clusters
	smoothEmit := false
	if !changed {
		t.mu.Lock()
		if now.Sub(t.lastEmitAt[did]) >= 200*time.Millisecond && clustersMoved(t.lastEmitPos[did], curClusters, 0.15) {
			smoothEmit = true
		}
		t.mu.Unlock()
	}
	if changed || smoothEmit {
		t.mu.Lock()
		t.lastEmitAt[did] = now
		t.lastEmitPos[did] = curClusters
		t.mu.Unlock()
		t.emitSnapshot(did)
	}
}

func (t *LiveTracker) SetZones(did string, zones []aqara.Zone) {
	t.EnsureDevice(did)
	t.mu.Lock()
	f := t.filters[did]
	t.mu.Unlock()
	f.SetZones(zones)
	if t.doors != nil {
		zm := aqara.BuildZoneMap(zones)
		t.doors.SetEdgeBlocks(did, zm.EdgeBlocks)
		t.doors.SetEntranceZones(did, zones)
	}
}

func (t *LiveTracker) SetIgnoredZones(did string, names []string) {
	t.EnsureDevice(did)
	t.mu.Lock()
	f := t.filters[did]
	t.mu.Unlock()
	f.SetIgnoredZones(names)
}

func (t *LiveTracker) ActiveRangeIDs(did string) []int {
	t.mu.Lock()
	f := t.filters[did]
	t.mu.Unlock()
	if f == nil {
		return nil
	}
	return f.ActiveRangeIDs(t.clock())
}

func (t *LiveTracker) UpdateFilterConfig(cfg FilterConfig) {
	t.mu.Lock()
	t.filterCfg = cfg
	for _, f := range t.filters {
		f.UpdateConfig(cfg)
	}
	t.mu.Unlock()
}

func (t *LiveTracker) SetOccupied(did string, occupied bool) {
	t.mu.Lock()
	isLocal := t.localOnly[did]
	t.mu.Unlock()
	if isLocal {
		if !occupied {
			t.mu.Lock()
			f := t.filters[did]
			t.mu.Unlock()
			if t.doors != nil && f != nil {
				t.doors.FlushDevice(did, t.clock(), f.EntranceBlocks())
			}
			if f != nil {
				f.Reset()
			}
			t.emitSnapshot(did)
		}
		return
	}
	t.EnsureDevice(did)
	t.leases.SetOccupied(did, occupied)
	if !occupied {
		t.mu.Lock()
		f := t.filters[did]
		t.mu.Unlock()
		if t.doors != nil && f != nil {
			t.doors.FlushDevice(did, t.clock(), f.EntranceBlocks())
		}
		f.Reset()
		t.emitSnapshot(did)
	}
	t.wake()
}

func (t *LiveTracker) LeaseViewer(did, viewerID string, ttl time.Duration) {
	t.EnsureDevice(did)
	t.leases.LeaseViewer(did, viewerID, ttl)
	t.wake()
}

func (t *LiveTracker) ReleaseViewer(did, viewerID string) {
	t.leases.ReleaseViewer(did, viewerID)
	t.wake()
}

func (t *LiveTracker) NotifyAuthRestored() {
	t.leases.ClearAllRefusals()
	t.mu.Lock()
	for did := range t.filters {
		t.reachable[did] = true
		if t.statuses[did] == StatusNoSession || t.statuses[did] == StatusRefused || t.statuses[did] == StatusCircuitOpen {
			t.statuses[did] = StatusIdle
		}
	}
	t.mu.Unlock()
	t.emitAll()
	t.wake()
}

func (t *LiveTracker) Snapshot(did string) RoomSnapshot {
	t.mu.Lock()
	f, ok := t.filters[did]
	status := t.statuses[did]
	streaming := t.streaming[did]
	avail := t.reachable[did]
	t.mu.Unlock()
	if !ok {
		return RoomSnapshot{DID: did, Available: false, CloudStatus: StatusIdle, ZoneCounts: map[string]int{}}
	}
	return f.Snapshot(did, status, avail, streaming)
}

func (t *LiveTracker) Start(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	t.mu.Lock()
	t.cancel = cancel
	t.doneCh = make(chan struct{})
	t.mu.Unlock()
	go t.supervise(ctx)
}

func (t *LiveTracker) Stop() {
	t.mu.Lock()
	cancel := t.cancel
	done := t.doneCh
	t.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (t *LiveTracker) wake() {
	select {
	case t.wakeCh <- struct{}{}:
	default:
	}
}

func (t *LiveTracker) supervise(ctx context.Context) {
	defer close(t.doneCh)
	retryDelay := RetryMinDelay

	for {
		if ctx.Err() != nil {
			return
		}
		if open, wait := t.leases.BreakerOpen(); open {
			t.setAllStatus(StatusCircuitOpen, false, false)
			if wait > 5*time.Second {
				wait = 5 * time.Second
			}
			t.waitOrWake(ctx, wait)
			continue
		}
		wanted := t.leases.Watched()
		if len(wanted) == 0 {
			t.tickAllFilters()
			t.markIdleDevices()
			t.waitOrWake(ctx, t.readTick)
			continue
		}
		if !t.cloud.Status().SignedIn {
			t.setDevicesStatus(wanted, StatusNoSession, false, false)
			t.waitOrWake(ctx, 5*time.Second)
			continue
		}
		if _, err := t.cloud.EnsureFresh(ctx, aqara.RefreshMargin); err != nil && errors.Is(err, aqara.ErrAuth) {
			t.setDevicesStatus(wanted, StatusNoSession, false, false)
			t.waitOrWake(ctx, 10*time.Second)
			continue
		}

		err := t.runSession(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			retryDelay = RetryMinDelay
			continue
		}
		if errors.Is(err, aqara.ErrAuth) {
			t.setDevicesStatus(t.leases.Watched(), StatusNoSession, false, false)
			t.waitOrWake(ctx, 10*time.Second)
			continue
		}
		if t.leases.RecordFailure() {
			t.log.Warn("lumicore cloud circuit breaker opened", "err", err)
			t.setAllStatus(StatusCircuitOpen, false, false)
			continue
		}
		t.log.Warn("lumicore push socket error; backing off", "err", err, "retry_in", retryDelay)
		t.setDevicesStatus(t.leases.Watched(), StatusCloudError, false, false)
		t.waitOrWake(ctx, retryDelay)
		retryDelay *= 2
		if retryDelay > RetryMaxDelay {
			retryDelay = RetryMaxDelay
		}
	}
}

func (t *LiveTracker) runSession(ctx context.Context) error {
	wsURL, headers, err := t.cloud.PushSocketConfig()
	if err != nil {
		return err
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, ConnectTimeout)
	conn, err := t.dial(dialCtx, wsURL, headers)
	cancelDial()
	if err != nil {
		return err
	}
	defer conn.Close()

	subscribed := make(map[string]time.Time)
	beats := make(map[string]time.Time)
	clientID := ""
	opened := t.clock()
	lastPing := opened

	defer func() {
		if clientID != "" {
			unsubCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			for did := range subscribed {
				_ = t.cloud.ViewUnsubscribe(unsubCtx, did, clientID)
			}
			cancel()
		}
		for did := range subscribed {
			t.setDeviceStreaming(did, false)
		}
	}()

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		wantedList := t.leases.Watched()
		if len(wantedList) == 0 {
			return nil
		}
		wanted := make(map[string]struct{}, len(wantedList))
		for _, d := range wantedList {
			wanted[d] = struct{}{}
		}

		now := t.clock()
		if clientID != "" {
			if err := t.syncSubscriptions(ctx, clientID, subscribed, beats, wanted, now); err != nil {
				return err
			}
		} else if now.Sub(opened) > ConnectTimeout {
			return errors.New("push socket sent no uniqueKey client id")
		}

		if now.Sub(lastPing) >= SocketPingPeriod {
			if err := conn.Ping(); err != nil {
				return err
			}
			lastPing = now
		}

		t.tickAllFilters()

		text, err := conn.ReadText(t.readTick)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}

		var raw any
		if err := json.Unmarshal([]byte(text), &raw); err != nil {
			continue
		}
		if obj, ok := raw.(map[string]any); ok {
			if uk, ok := obj["uniqueKey"].(string); ok && uk != "" {
				clientID = uk
				t.leases.RecordSuccess()
				continue
			}
		}
		for _, frame := range extractPositionFrames(raw) {
			if _, ok := subscribed[frame.did]; !ok {
				continue
			}
			t.leases.RecordSuccess()
			t.handleFrame(frame.did, frame.targets)
		}
	}
}

func (t *LiveTracker) syncSubscriptions(ctx context.Context, clientID string, subscribed, beats map[string]time.Time, wanted map[string]struct{}, now time.Time) error {
	for did := range subscribed {
		if _, ok := wanted[did]; !ok {
			delete(subscribed, did)
			delete(beats, did)
			_ = t.cloud.ViewUnsubscribe(ctx, did, clientID)
			t.setDeviceState(did, StatusIdle, true, false)
		}
	}
	for did := range wanted {
		since, exists := subscribed[did]
		if exists && now.Sub(since) < t.resubPeriod {
			continue
		}
		if exists {
			_ = t.cloud.ViewUnsubscribe(ctx, did, clientID)
		}
		if err := t.cloud.ViewSubscribe(ctx, did, clientID); err != nil {
			if errors.Is(err, aqara.ErrAuth) {
				return err
			}
			if aqara.IsNotOnAccount(err) {
				t.leases.RefuseDevice(did)
				t.setDeviceState(did, StatusRefused, false, false)
				continue
			}
			return err
		}
		subscribed[did] = now
		if !exists {
			if t.doors != nil {
				t.doors.MarkStreamStarted(did, now)
			}
			t.setDeviceState(did, StatusWatching, true, true)
		}
	}
	for did := range subscribed {
		if lastBeat, ok := beats[did]; !ok || now.Sub(lastBeat) >= t.hbPeriod {
			beats[did] = now
			if err := t.cloud.ViewHeartbeat(ctx, did); err != nil && errors.Is(err, aqara.ErrAuth) {
				return err
			}
		}
	}
	return nil
}

type posFrame struct {
	did     string
	targets []aqara.RawTarget
}

func extractPositionFrames(msg any) []posFrame {
	var items []any
	switch v := msg.(type) {
	case []any:
		items = v
	case map[string]any:
		items = []any{v}
	default:
		return nil
	}
	var out []posFrame
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		res, ok := m["result"].(map[string]any)
		if !ok || res["attr"] != aqara.RIDPositions {
			continue
		}
		did, _ := res["subjectId"].(string)
		if did == "" {
			continue
		}
		out = append(out, posFrame{did: did, targets: aqara.ParseLiveTargets(res["value"])})
	}
	return out
}

func (t *LiveTracker) handleFrame(did string, targets []aqara.RawTarget) {
	t.mu.Lock()
	f, ok := t.filters[did]
	wasLive := t.statuses[did] == StatusLive
	t.statuses[did] = StatusLive
	t.streaming[did] = true
	t.reachable[did] = true
	t.mu.Unlock()
	if !ok {
		return
	}
	now := t.clock()
	fastExit := false
	if t.doors != nil {
		valid := f.FilterValidTargets(targets)
		fastExit = t.doors.ObserveFrame(did, now, valid, f.EntranceBlocks())
	}
	changed := f.IngestWithDoor(now, targets, fastExit)
	// Stream smooth ~4 Hz position updates whenever a person moves >= 0.15 blocks (0 extra Aqara API calls)
	// so LumiCore Studio dots glide smoothly across the 16x20 grid instead of jumping between zones.
	curClusters := f.Snapshot(did, StatusLive, true, true).Clusters
	smoothEmit := false
	if !changed {
		t.mu.Lock()
		minPeriod := 250 * time.Millisecond
		if t.leases.HasViewerLease(did) {
			minPeriod = 180 * time.Millisecond
		}
		if now.Sub(t.lastEmitAt[did]) >= minPeriod && clustersMoved(t.lastEmitPos[did], curClusters, 0.15) {
			smoothEmit = true
		}
		t.mu.Unlock()
	}
	if changed || !wasLive || smoothEmit {
		t.mu.Lock()
		t.lastEmitAt[did] = now
		t.lastEmitPos[did] = curClusters
		t.mu.Unlock()
		t.emitSnapshot(did)
	}
}

func clustersMoved(prev, cur []Cluster, minDelta float64) bool {
	if len(prev) != len(cur) {
		return true
	}
	for i := range cur {
		if math.Hypot(cur[i].Col-prev[i].Col, cur[i].Row-prev[i].Row) >= minDelta {
			return true
		}
	}
	return false
}

func (t *LiveTracker) tickAllFilters() {
	now := t.clock()
	if t.doors != nil {
		t.doors.Tick(now)
	}
	t.mu.Lock()
	dids := make([]string, 0, len(t.filters))
	for d := range t.filters {
		dids = append(dids, d)
	}
	t.mu.Unlock()
	for _, did := range dids {
		t.mu.Lock()
		f := t.filters[did]
		t.mu.Unlock()
		if f != nil && f.Tick(now) {
			t.emitSnapshot(did)
		}
	}
}

func (t *LiveTracker) markIdleDevices() {
	signedIn := t.cloud.Status().SignedIn
	t.mu.Lock()
	var changed []string
	for did, st := range t.statuses {
		if st == StatusRefused || t.localOnly[did] {
			continue
		}
		want, avail := StatusIdle, true
		if !signedIn {
			want, avail = StatusNoSession, false
		}
		if st != want || t.streaming[did] || t.reachable[did] != avail {
			t.statuses[did] = want
			t.streaming[did] = false
			t.reachable[did] = avail
			changed = append(changed, did)
		}
	}
	t.mu.Unlock()
	for _, did := range changed {
		t.emitSnapshot(did)
	}
}

func (t *LiveTracker) setDeviceState(did, status string, avail, streaming bool) {
	t.mu.Lock()
	changed := t.statuses[did] != status || t.reachable[did] != avail || t.streaming[did] != streaming
	t.statuses[did] = status
	t.reachable[did] = avail
	t.streaming[did] = streaming
	t.mu.Unlock()
	if changed {
		t.emitSnapshot(did)
	}
}

func (t *LiveTracker) setDeviceStreaming(did string, streaming bool) {
	t.mu.Lock()
	changed := t.streaming[did] != streaming
	t.streaming[did] = streaming
	t.mu.Unlock()
	if changed {
		t.emitSnapshot(did)
	}
}

func (t *LiveTracker) setDevicesStatus(dids []string, status string, avail, streaming bool) {
	for _, d := range dids {
		t.setDeviceState(d, status, avail, streaming)
	}
}

func (t *LiveTracker) setAllStatus(status string, avail, streaming bool) {
	t.mu.Lock()
	dids := make([]string, 0, len(t.filters))
	for d := range t.filters {
		dids = append(dids, d)
	}
	t.mu.Unlock()
	t.setDevicesStatus(dids, status, avail, streaming)
}

func (t *LiveTracker) emitSnapshot(did string) {
	if t.onEvent != nil {
		t.onEvent(t.Snapshot(did))
	}
}

func (t *LiveTracker) emitAll() {
	t.mu.Lock()
	dids := make([]string, 0, len(t.filters))
	for d := range t.filters {
		dids = append(dids, d)
	}
	t.mu.Unlock()
	for _, d := range dids {
		t.emitSnapshot(d)
	}
}

func (t *LiveTracker) waitOrWake(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-t.wakeCh:
	case <-timer.C:
	}
}
