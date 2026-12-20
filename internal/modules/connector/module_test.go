package connector

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"VLX_ChatBridge/internal/core/config"
	"VLX_ChatBridge/internal/core/events"
)

func TestConnectorRetriesImmediatelyAfterSocketRestart(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "vlx_control.sock")

	l1, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen 1 failed: %v", err)
	}

	got1 := make(chan ConnectorPayload, 1)
	go func() {
		conn, err := l1.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		line, err := bufio.NewReader(conn).ReadBytes('\n')
		if err != nil {
			return
		}
		var ev ConnectorPayload
		if json.Unmarshal(line, &ev) == nil {
			got1 <- ev
		}
	}()

	cfg := &config.Config{
		Connector: config.ConnectorConfig{
			IPCControlOut: true,
			ControlSocket: sockPath,
		},
	}
	mod := NewModule(cfg, nil)
	if err := mod.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = mod.Stop() }()

	// First IPC event establishes connection to listener 1
	events.ControlBroadcastChan <- []byte(`{"type":"ipc_control","action":"set_egress_state","target":"twitch","payload":{"enabled":true}}`)
	select {
	case ev := <-got1:
		if ev.Action != "set_egress_state" || ev.Target != "twitch" {
			t.Fatalf("unexpected first event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first IPC event")
	}

	// Simulate VisionBridge restart: close listener 1, remove socket, bind fresh listener 2
	_ = l1.Close()
	_ = os.Remove(sockPath)
	l2, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen 2 failed: %v", err)
	}
	defer l2.Close()

	got2 := make(chan ConnectorPayload, 1)
	go func() {
		conn, err := l2.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		line, err := bufio.NewReader(conn).ReadBytes('\n')
		if err != nil {
			return
		}
		var ev ConnectorPayload
		if json.Unmarshal(line, &ev) == nil {
			got2 <- ev
		}
	}()

	// Allow peer close to propagate on unix socket
	time.Sleep(30 * time.Millisecond)

	// Next single IPC command MUST NOT be dropped — reconnect+retry must deliver it on first try
	events.ControlBroadcastChan <- []byte(`{"type":"ipc_control","action":"set_egress_state","target":"twitch","payload":{"enabled":false}}`)
	select {
	case ev := <-got2:
		if ev.Action != "set_egress_state" || ev.Target != "twitch" {
			t.Fatalf("unexpected second event after restart: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first IPC event after VisionBridge restart was dropped instead of retried")
	}
}
