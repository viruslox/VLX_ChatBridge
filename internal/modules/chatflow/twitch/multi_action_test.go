package twitch

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestExecuteMultiActions_SequentialOrderAndNoDataRace(t *testing.T) {
	var mu sync.Mutex
	var order []string
	var customCT string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		// Deliberately delay step 1 so concurrent execution would scramble ordering
		if body["step"] == "1" {
			time.Sleep(25 * time.Millisecond)
		}
		mu.Lock()
		order = append(order, body["step"])
		if body["step"] == "2" {
			customCT = r.Header.Get("Content-Type")
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	actions := []ActionPayload{
		{"transport": "webhook", "method": "POST", "url": srv.URL, "payload": map[string]string{"step": "1"}},
		{"transport": "webhook", "method": "POST", "url": srv.URL, "headers": map[string]interface{}{"Content-Type": "text/plain"}, "payload": map[string]string{"step": "2"}},
		{"transport": "webhook", "method": "POST", "url": srv.URL, "payload": map[string]string{"step": "3"}},
		{"transport": "ipc", "action": "set_egress_state", "target": "twitch"},
	}

	// 1. Verify strict sequential ordering
	ExecuteMultiActionsSync(actions, "enable", true, func(any) {}, zap.NewNop())

	mu.Lock()
	gotOrder := append([]string(nil), order...)
	gotCT := customCT
	mu.Unlock()

	if len(gotOrder) != 3 || gotOrder[0] != "1" || gotOrder[1] != "2" || gotOrder[2] != "3" {
		t.Fatalf("expected deterministic sequential order [1 2 3], got %v", gotOrder)
	}
	if gotCT != "text/plain" {
		t.Errorf("expected custom Content-Type 'text/plain' preserved, got %q", gotCT)
	}

	// Verify shared original action map was NOT mutated
	if _, mutated := actions[3]["command"]; mutated {
		t.Fatalf("shared ActionPayload map was mutated in place: %+v", actions[3])
	}

	// 2. Race detector stress test: 20 concurrent goroutines sharing the same actions slice
	var wg sync.WaitGroup
	ipcOnly := []ActionPayload{
		{"transport": "ipc", "action": "reload", "target": "chromium"},
	}
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(b bool) {
			defer wg.Done()
			ExecuteMultiActionsSync(ipcOnly, "reload", b, func(any) {}, zap.NewNop())
		}(i%2 == 0)
	}
	wg.Wait()
}
