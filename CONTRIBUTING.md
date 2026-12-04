# Contributing to LumiCore

LumiCore is designed so adding support for a new Aqara product (such as the **FP1E**, **U200**, **G4**, **P2**, **T1M**, or **M3**) takes **one Go package and zero Python changes**.

Because the Home Assistant Marketplace integration dynamically discovers supported hardware models and Home Assistant entities from `GET /api/v1/drivers`, any new Go `devices.Driver` you register automatically appears in Home Assistant with its sensors, binary sensors, selects, switches, and buttons.

---

## Adding a New Aqara Device Driver (3 Steps)

### Step 1: Create `internal/devices/<product>/driver.go`

Implement the `devices.Driver` interface from [`internal/devices/driver.go`](internal/devices/driver.go):

```go
package fp1e

import (
    "context"
    "fmt"

    "github.com/charles-d-burton/lumicore/internal/aqara"
    "github.com/charles-d-burton/lumicore/internal/devices"
)

type Driver struct{}

func New() *Driver { return &Driver{} }

func (d *Driver) Info() devices.DriverInfo {
    return devices.DriverInfo{
        Name:              "fp1e",
        DisplayName:       "Aqara Presence Sensor FP1E",
        SupportedModels:   []string{"PS-S03D", "PS-S03E"},
        SupportsLiveTrack: false,
        Entities: []devices.EntitySpec{
            {
                Key:            "sensitivity",
                Platform:       "select", // sensor | binary_sensor | select | switch | button
                Name:           "Sensitivity",
                Options:        []string{"Low", "Medium", "High"},
                EntityCategory: "config",
                Command:        "set_sensitivity",
                RequiresCloud:  true,
            },
            {
                Key:            "refresh",
                Platform:       "button",
                Name:           "Refresh",
                EntityCategory: "diagnostic",
                Icon:           "mdi:refresh",
                Command:        "refresh",
                RequiresCloud:  false,
            },
        },
    }
}

func (d *Driver) Refresh(ctx context.Context, cloud *aqara.Client, did string) (devices.RefreshResult, error) {
    rids, err := cloud.QueryRIDs(ctx, did, []string{"14.1.85"})
    if err != nil {
        return devices.RefreshResult{}, err
    }
    return devices.RefreshResult{
        Values: map[string]any{
            "sensitivity": map[string]string{"1": "Low", "2": "Medium", "3": "High"}[rids["14.1.85"]],
        },
    }, nil
}

func (d *Driver) HandleCommand(ctx context.Context, cloud *aqara.Client, did, command string, payload map[string]any) error {
    switch command {
    case "set_sensitivity":
        opt, _ := payload["option"].(string)
        code := map[string]string{"Low": "1", "Medium": "2", "High": "3"}[opt]
        if code == "" {
            return fmt.Errorf("invalid sensitivity %q", opt)
        }
        return cloud.WriteRID(ctx, did, "14.1.85", code)
    default:
        return fmt.Errorf("unsupported fp1e command %q", command)
    }
}
```

#### Important Aqara Protocol Notes
- **Resource values in `cloud.WriteRID` MUST be strings** (e.g. `"1"`, `"2"`, `"3"`). The only integer write in Aqara's protocol is `RIDViewHeartbeat` (`"4.22.85"` = `1`), handled automatically by `Client.WriteRawRID`.
- **Keep `RequiresCloud` accurate:** Any entity that depends on Aqara Cloud state should set `RequiresCloud: true` so Home Assistant marks it `unavailable` (instead of stale `0` / `off`) when the cloud session expires or drops.
- **No external Go dependencies:** LumiCore stays 100% pure Go stdlib (`CGO_ENABLED=0`) so cross-platform binaries remain tiny and deterministic.

### Step 2: Register the Driver

Register your driver in [`cmd/lumicore/main.go`](cmd/lumicore/main.go) (inside `buildRegistry()`) and verify `./bin/lumicore drivers` lists it:

```go
reg, err := devices.NewDefaultRegistry(
    fp2.New(),
    fp1e.New(),
)
```

### Optional: Implementing `devices.Learner` (Pluggable Sensor Learning)

If your Aqara sensor supports behavioral or environmental learning over time (such as the FP2's doorway discovery, an FP1E's noise-floor calibration, or a lock/contact sensor's entry pattern learning), implement the optional [`devices.Learner`](internal/devices/driver.go) interface on your driver:

```go
type Learner interface {
    LearningKind() string
    Observe(did string, now time.Time, event any) (any, bool)
    Report(did string) LearningReport
    ApplyLearned(ctx context.Context, cloud *aqara.Client, did string, payload map[string]any) error
    ResetLearned(did string) error
}
```

Any driver implementing `devices.Learner` automatically gets:
- `learning` reports embedded in `GET /api/v1/devices` and WebSocket snapshots
- `GET /api/v1/devices/{did}/learning`
- `POST /api/v1/devices/{did}/learning/apply`
- `POST /api/v1/devices/{did}/learning/reset`

#### Lock-Free Channel Pattern for Stateful Learners (`internal/stream`)

All stateful sensor processors and learners in LumiCore should use [`internal/stream.Store[S, Snap]`](internal/stream/store.go) instead of `sync.Mutex` / `sync.RWMutex`:

```go
type myState struct {
    samples map[string]int
}
type mySnap struct {
    reports map[string]devices.LearningReport
}

store := stream.NewStore(
    myState{samples: make(map[string]int)},
    func(s *myState) mySnap { /* build immutable snapshot */ },
    stream.WithOnClose[myState, mySnap](func(s *myState) { /* flush to disk */ }),
)

// Stream updates into the single-owner channel (async via Send, or synchronous via Do):
store.Send(func(s *myState) bool {
    s.samples[did]++
    return true // republish immutable snapshot via atomic.Pointer
})

// Concurrent HTTP/WS readers call Snapshot() with zero locks:
rep := store.Snapshot().reports[did]
```

If your driver owns a `stream.Store`, implement `Close() error` (`io.Closer`); `devices.Registry.Close()` (invoked by `Server.Stop()`) will automatically drain and close it on shutdown.

See [`internal/tracker/doors.go`](internal/tracker/doors.go) and [`internal/devices/fp2/driver.go`](internal/devices/fp2/driver.go) for the full reference implementation (`LearningKind() == "doorways"`).

### Step 3: Add Unit Tests & Run Checks

Add tests under `internal/devices/<product>/driver_test.go` (or `internal/devices/driver_test.go`) covering:
- `Info()` model codes & valid `EntitySpec` platforms (`sensor`, `binary_sensor`, `select`, `switch`, `button`)
- `Refresh()` mapping Aqara RID values to HA entity values
- `HandleCommand()` payload validation and `WriteRID` calls

Then run the full validation suite before opening a PR:

```bash
go vet ./...
go test -race -v ./...
make dist
python3 -m py_compile custom_components/lumicore/*.py
```

---

## Pull Request Checklist

- [ ] Pure Go standard library only (no new third-party `go.mod` dependencies)
- [ ] `go vet ./...` and `go test -race ./...` pass
- [ ] New hardware model IDs match what HomeKit / Matter / Zigbee reports in Home Assistant's Device Registry
- [ ] Documented any new Aqara resource IDs (`RID`) clearly in comments
