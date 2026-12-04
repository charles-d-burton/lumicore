package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
	"github.com/charles-d-burton/lumicore/internal/devices"
	"github.com/charles-d-burton/lumicore/internal/devices/fp2"
	"github.com/charles-d-burton/lumicore/internal/devices/local2d"
	"github.com/charles-d-burton/lumicore/internal/mqtt"
	"github.com/charles-d-burton/lumicore/internal/server"
	"github.com/charles-d-burton/lumicore/internal/tracker"
)

var version = "0.1.0"

// AppOptions matches /data/options.json written by Home Assistant Supervisor for HA Apps.
type AppOptions struct {
	ListenAddr          string   `json:"listen_addr"`
	StateDir            string   `json:"state_dir"`
	APIToken            string   `json:"api_token"`
	LogLevel            string   `json:"log_level"`
	OccupancyGated      *bool    `json:"occupancy_gated"`
	OccupancyCooldownS  int      `json:"occupancy_cooldown_sec"`
	MinSeparationBlocks float64  `json:"min_separation_blocks"`
	DwellIncreaseS      int      `json:"dwell_increase_sec"`
	DwellDecreaseS      int      `json:"dwell_decrease_sec"`
	StaleTimeoutS       int      `json:"stale_timeout_sec"`
	MQTTHost            string   `json:"mqtt_host"`
	MQTTPort            int      `json:"mqtt_port"`
	MQTTUser            string   `json:"mqtt_username"`
	MQTTPass            string   `json:"mqtt_password"`
	MQTTDiscoveryPrefix string   `json:"mqtt_discovery_prefix"`
	ManualSerials       []string `json:"manual_serials"`
}

// buildRegistry registers every built-in Aqara device driver.
// Contributors adding a new Aqara product register their driver here.
func buildRegistry() (*devices.Registry, error) {
	return devices.NewDefaultRegistry(
		fp2.New(),
		local2d.New(),
	)
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "login":
			runLogin(os.Args[2:])
			return
		case "status":
			runStatus(os.Args[2:])
			return
		case "drivers":
			runDrivers()
			return
		case "version", "--version", "-v":
			fmt.Println("lumicore", version)
			return
		case "serve":
			runServe(os.Args[2:])
			return
		}
	}
	runServe(os.Args[1:])
}

func runDrivers() {
	reg, err := buildRegistry()
	if err != nil {
		fmt.Fprintf(os.Stderr, "registry error: %v\n", err)
		os.Exit(1)
	}
	raw, _ := json.MarshalIndent(reg.AllInfo(), "", "  ")
	fmt.Println(string(raw))
}

func runServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	opts := loadOptionsFile("/data/options.json")

	defaultAddr := firstNonEmpty(opts.ListenAddr, os.Getenv("LUMICORE_LISTEN_ADDR"), ":8765")
	defaultState := firstNonEmpty(opts.StateDir, os.Getenv("LUMICORE_STATE_DIR"), defaultStateDir())
	defaultGated := true
	if opts.OccupancyGated != nil {
		defaultGated = *opts.OccupancyGated
	}

	addr := fs.String("listen", defaultAddr, "HTTP/WS listen address")
	stateDir := fs.String("state-dir", defaultState, "Directory for Aqara session and zone backups")
	apiToken := fs.String("api-token", firstNonEmpty(opts.APIToken, os.Getenv("LUMICORE_API_TOKEN")), "Optional Bearer token protecting the API")
	logLevel := fs.String("log-level", firstNonEmpty(opts.LogLevel, os.Getenv("LUMICORE_LOG_LEVEL"), "info"), "Log level (debug, info, warn, error)")
	gated := fs.Bool("occupancy-gated", defaultGated, "Only stream Aqara live positions while room local presence is occupied")
	cooldownSec := fs.Int("occupancy-cooldown", nonZero(opts.OccupancyCooldownS, 45), "Seconds to keep streaming after occupancy clears")
	minSep := fs.Float64("min-separation", nonZeroF(opts.MinSeparationBlocks, 2.5), "Min 16x20 grid blocks between distinct people")
	dwellInc := fs.Int("dwell-increase", nonZero(opts.DwellIncreaseS, 6), "Seconds required before people_count increases")
	dwellDec := fs.Int("dwell-decrease", nonZero(opts.DwellDecreaseS, 4), "Seconds required before people_count decreases")
	staleSec := fs.Int("stale-timeout", nonZero(opts.StaleTimeoutS, 10), "Seconds of silence before decaying people_count to 0")
	mqttHost := fs.String("mqtt-host", firstNonEmpty(opts.MQTTHost, os.Getenv("MQTT_HOST")), "Optional MQTT broker host for HA MQTT Discovery")
	mqttPort := fs.Int("mqtt-port", nonZero(opts.MQTTPort, 1883), "MQTT broker port")
	mqttUser := fs.String("mqtt-user", firstNonEmpty(opts.MQTTUser, os.Getenv("MQTT_USER")), "MQTT username")
	mqttPass := fs.String("mqtt-pass", firstNonEmpty(opts.MQTTPass, os.Getenv("MQTT_PASS")), "MQTT password")
	mqttPrefix := fs.String("mqtt-discovery-prefix", firstNonEmpty(opts.MQTTDiscoveryPrefix, "homeassistant"), "HA MQTT discovery prefix")
	serialsCSV := fs.String("serials", strings.Join(opts.ManualSerials, ","), "Optional comma-separated Aqara 12-hex serials (e.g. 54EF44A1B2C3)")
	_ = fs.Parse(args)

	logger := newLogger(*logLevel)
	reg, err := buildRegistry()
	if err != nil {
		logger.Error("failed to initialize device registry", "err", err)
		os.Exit(1)
	}

	store := aqara.NewSessionStore(filepath.Join(*stateDir, "session.json"))
	cloud := aqara.NewClient(store)

	leaseCfg := tracker.DefaultLeaseConfig()
	leaseCfg.OccupancyGated = *gated
	leaseCfg.OccupancyCooldown = time.Duration(*cooldownSec) * time.Second
	leases := tracker.NewLeaseManager(leaseCfg, nil)

	filterCfg := tracker.FilterConfig{
		MinSeparationBlocks: *minSep,
		DwellIncrease:       time.Duration(*dwellInc) * time.Second,
		DwellDecrease:       time.Duration(*dwellDec) * time.Second,
		StaleTimeout:        time.Duration(*staleSec) * time.Second,
	}

	var mqttClient *mqtt.Client
	if strings.TrimSpace(*mqttHost) != "" {
		mqttClient = mqtt.NewClient(mqtt.Config{
			Host:            *mqttHost,
			Port:            *mqttPort,
			Username:        *mqttUser,
			Password:        *mqttPass,
			DiscoveryPrefix: *mqttPrefix,
		}, logger)
	}

	srv := server.New(cloud, reg, leases, filterCfg, mqttClient, *stateDir, *apiToken, logger)

	for raw := range strings.SplitSeq(*serialsCSV, ",") {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if _, err := srv.RegisterDevice(s, "", "fp2", "", "", false); err != nil {
			logger.Warn("ignoring invalid manual serial", "serial", s, "err", err)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv.Start(ctx)
	defer srv.Stop()

	if err := srv.ListenAndServe(ctx, *addr); err != nil {
		logger.Error("daemon exited with error", "err", err)
		os.Exit(1)
	}
}

func runLogin(args []string) {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	stateDir := fs.String("state-dir", firstNonEmpty(os.Getenv("LUMICORE_STATE_DIR"), defaultStateDir()), "State directory")
	account := fs.String("account", "", "Aqara account email or phone")
	country := fs.String("country", "US", "ISO 3166 country code (e.g. US, GB, DE, CA)")
	password := fs.String("password", "", "Aqara password (omit to prompt)")
	_ = fs.Parse(args)

	if *account == "" {
		fmt.Fprintln(os.Stderr, "error: --account is required")
		os.Exit(2)
	}
	pass := *password
	if pass == "" {
		fmt.Print("Aqara password: ")
		sc := bufio.NewScanner(os.Stdin)
		if sc.Scan() {
			pass = strings.TrimSpace(sc.Text())
		}
	}
	store := aqara.NewSessionStore(filepath.Join(*stateDir, "session.json"))
	cloud := aqara.NewClient(store)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := cloud.Login(ctx, *account, pass, *country)
	if err != nil {
		fmt.Fprintf(os.Stderr, "login failed: %v\n", err)
		os.Exit(1)
	}
	raw, _ := json.MarshalIndent(st, "", "  ")
	fmt.Println(string(raw))
}

func runStatus(args []string) {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	stateDir := fs.String("state-dir", firstNonEmpty(os.Getenv("LUMICORE_STATE_DIR"), defaultStateDir()), "State directory")
	_ = fs.Parse(args)
	store := aqara.NewSessionStore(filepath.Join(*stateDir, "session.json"))
	cloud := aqara.NewClient(store)
	raw, _ := json.MarshalIndent(cloud.Status(), "", "  ")
	fmt.Println(string(raw))
}

func loadOptionsFile(path string) AppOptions {
	var opts AppOptions
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &opts)
	}
	return opts
}

func defaultStateDir() string {
	if fi, err := os.Stat("/data"); err == nil && fi.IsDir() {
		return "/data/lumicore"
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "./state"
	}
	return filepath.Join(home, ".lumicore")
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func nonZero(v, fallback int) int {
	if v > 0 {
		return v
	}
	return fallback
}

func nonZeroF(v, fallback float64) float64 {
	if v > 0 {
		return v
	}
	return fallback
}
