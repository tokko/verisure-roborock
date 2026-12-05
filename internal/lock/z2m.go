// Package lock controls Zigbee door locks (e.g. Danalock V3-BTZB/BTZBE)
// through Zigbee2MQTT.
package lock

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// DefaultConfirmTimeout is how long Lock/Unlock wait for the device to report
// the requested state. Battery locks are end devices and can respond slowly.
const DefaultConfirmTimeout = 30 * time.Second

// Connect creates an MQTT client with automatic reconnect and one Z2MLock per
// friendly name. Lock state subscriptions are (re)made on every connect.
func Connect(url, username, password, baseTopic string, names []string) ([]*Z2MLock, mqtt.Client, error) {
	var locks []*Z2MLock
	opts := mqtt.NewClientOptions().
		AddBroker(url).
		SetClientID(fmt.Sprintf("verisure-roborock-%d", time.Now().UnixNano())).
		SetUsername(username).
		SetPassword(password).
		SetAutoReconnect(true).
		SetConnectRetry(true).
		SetConnectRetryInterval(10 * time.Second).
		SetMaxReconnectInterval(time.Minute).
		SetOnConnectHandler(func(mqtt.Client) {
			slog.Info("lock: mqtt connected", "broker", url)
			for _, l := range locks {
				go l.Subscribe()
			}
		}).
		SetConnectionLostHandler(func(_ mqtt.Client, err error) {
			slog.Warn("lock: mqtt connection lost", "err", err)
		})
	client := mqtt.NewClient(opts)
	locks = newZ2MLocks(client, baseTopic, names)
	// With ConnectRetry the token only completes once connected; attempts
	// continue in the background, so don't block startup on the broker.
	client.Connect()
	return locks, client, nil
}

// Z2MLock is one lock exposed by Zigbee2MQTT under baseTopic/name.
type Z2MLock struct {
	client         mqtt.Client
	name           string
	topic          string
	confirmTimeout time.Duration

	mu        sync.Mutex
	state     string // "LOCK" / "UNLOCK" as last reported by Z2M
	lockState string // "locked" / "unlocked" / "not_fully_locked"
	changed   chan struct{}
}

func newZ2MLocks(client mqtt.Client, baseTopic string, names []string) []*Z2MLock {
	baseTopic = strings.TrimSuffix(baseTopic, "/")
	locks := make([]*Z2MLock, 0, len(names))
	for _, n := range names {
		locks = append(locks, &Z2MLock{
			client:         client,
			name:           n,
			topic:          baseTopic + "/" + n,
			confirmTimeout: DefaultConfirmTimeout,
			changed:        make(chan struct{}),
		})
	}
	return locks
}

// Name returns the Zigbee2MQTT friendly name.
func (l *Z2MLock) Name() string { return l.name }

// State returns the last reported state and lock_state.
func (l *Z2MLock) State() (state, lockState string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state, l.lockState
}

// Subscribe listens for state reports from Zigbee2MQTT.
func (l *Z2MLock) Subscribe() {
	tok := l.client.Subscribe(l.topic, 1, func(_ mqtt.Client, msg mqtt.Message) {
		l.handleMessage(msg.Payload())
	})
	if tok.WaitTimeout(10*time.Second) && tok.Error() != nil {
		slog.Error("lock: subscribe failed", "lock", l.name, "err", tok.Error())
	}
}

func (l *Z2MLock) handleMessage(payload []byte) {
	var msg struct {
		State     string `json:"state"`
		LockState string `json:"lock_state"`
	}
	if err := json.Unmarshal(payload, &msg); err != nil {
		slog.Debug("lock: ignoring non-JSON message", "lock", l.name, "err", err)
		return
	}
	if msg.State == "" && msg.LockState == "" {
		return
	}

	l.mu.Lock()
	prevState, prevLockState := l.state, l.lockState
	if msg.State != "" {
		l.state = msg.State
	}
	if msg.LockState != "" {
		l.lockState = msg.LockState
	}
	state, lockState := l.state, l.lockState
	close(l.changed)
	l.changed = make(chan struct{})
	l.mu.Unlock()

	if state != prevState || lockState != prevLockState {
		slog.Info("lock: state report", "lock", l.name, "state", state, "lock_state", lockState)
		if lockState == "not_fully_locked" {
			slog.Warn("lock: bolt not fully locked — check the door", "lock", l.name)
		}
	}
}

// Lock locks the door and waits for confirmation.
func (l *Z2MLock) Lock(ctx context.Context) error { return l.command(ctx, "LOCK") }

// Unlock unlocks the door and waits for confirmation.
func (l *Z2MLock) Unlock(ctx context.Context) error { return l.command(ctx, "UNLOCK") }

func (l *Z2MLock) command(ctx context.Context, want string) error {
	payload := fmt.Sprintf(`{"state":%q}`, want)
	tok := l.client.Publish(l.topic+"/set", 1, false, payload)
	if !tok.WaitTimeout(10 * time.Second) {
		return fmt.Errorf("publish %s: timeout", want)
	}
	if err := tok.Error(); err != nil {
		return fmt.Errorf("publish %s: %w", want, err)
	}
	slog.Info("lock: command sent", "lock", l.name, "command", want)

	deadline := time.NewTimer(l.confirmTimeout)
	defer deadline.Stop()
	for {
		l.mu.Lock()
		confirmed := l.confirmedLocked(want)
		changed := l.changed
		l.mu.Unlock()
		if confirmed {
			slog.Info("lock: command confirmed", "lock", l.name, "command", want)
			return nil
		}
		select {
		case <-changed:
		case <-deadline.C:
			state, lockState := l.State()
			return fmt.Errorf("%s not confirmed within %s (state=%q lock_state=%q)", want, l.confirmTimeout, state, lockState)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// confirmedLocked reports whether the reported state matches want.
// lock_state is authoritative when present; otherwise state is used.
// Caller must hold l.mu.
func (l *Z2MLock) confirmedLocked(want string) bool {
	switch want {
	case "LOCK":
		if l.lockState != "" {
			return l.lockState == "locked"
		}
		return l.state == "LOCK"
	case "UNLOCK":
		if l.lockState != "" {
			return l.lockState == "unlocked"
		}
		return l.state == "UNLOCK"
	}
	return false
}
