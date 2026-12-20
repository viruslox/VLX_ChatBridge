package audiosource

import (
	"context"
	"os/exec"
	"testing"
	"time"

	"VLX_ChatBridge/internal/core/audio"
	"VLX_ChatBridge/internal/core/config"
)

func TestModule_StartStopLifecycleAndRaceFreePipe(t *testing.T) {
	cfg := &config.Config{
		AudioSource: config.AudioSourceConfig{
			Enable:    true,
			URL:       "srt://example.invalid:9999",
			Streaming: true,
		},
	}

	// Drain PCMChannel in background during the test
	stopDrain := make(chan struct{})
	gotChunk := make(chan struct{}, 1)
	go func() {
		for {
			select {
			case <-stopDrain:
				return
			case <-audio.PCMChannel:
				select {
				case gotChunk <- struct{}{}:
				default:
				}
			}
		}
	}()
	defer close(stopDrain)

	mod := NewModule(cfg, nil)
	mod.restartBackoff = 50 * time.Millisecond
	mod.buildCmd = func(ctx context.Context, _ string) *exec.Cmd {
		// Continuously emit raw bytes until context cancellation
		return exec.CommandContext(ctx, "sh", "-c", "while true; do printf '12345678'; sleep 0.01; done")
	}

	if err := mod.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	// Second Start must be a safe no-op
	if err := mod.Start(); err != nil {
		t.Fatalf("second Start failed: %v", err)
	}

	select {
	case <-gotChunk:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for PCM chunk from AudioSource")
	}

	startStop := time.Now()
	if err := mod.Stop(); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if time.Since(startStop) > 2*time.Second {
		t.Fatalf("Stop took too long: %v", time.Since(startStop))
	}

	// Second Stop must be a safe no-op
	if err := mod.Stop(); err != nil {
		t.Fatalf("second Stop failed: %v", err)
	}
}

func TestModule_StopInterruptsBackoffPromptly(t *testing.T) {
	cfg := &config.Config{
		AudioSource: config.AudioSourceConfig{
			Enable: true,
			URL:    "srt://example.invalid:9999",
		},
	}

	mod := NewModule(cfg, nil)
	mod.restartBackoff = 10 * time.Second
	mod.buildCmd = func(ctx context.Context, _ string) *exec.Cmd {
		// Exit immediately with failure so runLoop enters backoff wait
		return exec.CommandContext(ctx, "sh", "-c", "exit 1")
	}

	if err := mod.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// Give runLoop time to hit backoff sleep
	time.Sleep(100 * time.Millisecond)

	startStop := time.Now()
	if err := mod.Stop(); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if elapsed := time.Since(startStop); elapsed > 1*time.Second {
		t.Fatalf("Stop did not interrupt backoff promptly: took %v", elapsed)
	}
}
