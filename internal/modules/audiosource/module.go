package audiosource

import (
	"context"
	"log"
	"os"
	"os/exec"
	"sync"
	"time"

	"VLX_ChatBridge/internal/core/audio"
	"VLX_ChatBridge/internal/core/config"
	"VLX_ChatBridge/internal/core/module"
)

const defaultRestartBackoff = 5 * time.Second

type Module struct {
	config         *config.Config
	controller     module.Controller
	mu             sync.Mutex
	running        bool
	cancel         context.CancelFunc
	done           chan struct{}
	buildCmd       func(ctx context.Context, url string) *exec.Cmd
	restartBackoff time.Duration
}

func NewModule(cfg *config.Config, ctrl module.Controller) *Module {
	return &Module{
		config:         cfg,
		controller:     ctrl,
		buildCmd:       defaultFFmpegCommand,
		restartBackoff: defaultRestartBackoff,
	}
}

func defaultFFmpegCommand(ctx context.Context, url string) *exec.Cmd {
	return exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error",
		"-i", url,
		"-f", "s16le",  // raw 16-bit little-endian PCM
		"-ar", "48000", // 48kHz sample rate
		"-ac", "2",     // 2 channels (stereo)
		"pipe:1",       // Write to stdout
	)
}

func (m *Module) Start() error {
	log.Println("[AudioSource] Starting module...")

	if !m.config.AudioSource.Enable {
		log.Println("[AudioSource] Audio Source is disabled in config. Module will not start ingestion.")
		return nil
	}

	if m.config.AudioSource.URL == "" {
		log.Println("[AudioSource] Audio Source URL is empty. Module will not start ingestion.")
		return nil
	}

	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		log.Println("[AudioSource] Module is already running.")
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m.running = true
	m.cancel = cancel
	m.done = done
	m.mu.Unlock()

	go m.runLoop(ctx, done)

	log.Println("[AudioSource] Started successfully.")
	return nil
}

func (m *Module) Name() string {
	return "AudioSource"
}

func (m *Module) runLoop(ctx context.Context, done chan struct{}) {
	defer close(done)

	backoff := m.restartBackoff
	if backoff <= 0 {
		backoff = defaultRestartBackoff
	}

	for {
		if ctx.Err() != nil {
			return
		}

		err := m.run(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Printf("[AudioSource] FFmpeg error: %v. Restarting in %v...", err, backoff)
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		} else {
			// Normal exit (e.g. stopped)
			return
		}
	}
}

func (m *Module) run(ctx context.Context) error {
	builder := m.buildCmd
	if builder == nil {
		builder = defaultFFmpegCommand
	}
	cmd := builder(ctx, m.config.AudioSource.URL)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		log.Printf("[AudioSource] Failed to create stdout pipe for ffmpeg: %v", err)
		return err
	}

	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		log.Printf("[AudioSource] Failed to start ffmpeg: %v", err)
		return err
	}

	log.Printf("[AudioSource] Ingesting from %s", m.config.AudioSource.URL)

	buf := make([]byte, 3840) // 20ms of 48kHz stereo 16-bit PCM (48000 * 2 * 2 * 0.02)
	var readErr error
	for {
		if ctx.Err() != nil {
			break
		}

		n, err := stdout.Read(buf)
		if n > 0 {
			// Copy the slice so we don't hold the buffer in the channel
			chunk := make([]byte, n)
			copy(chunk, buf[:n])

			if m.config.AudioSource.Streaming || m.config.AudioSource.Discord {
				select {
				case audio.PCMChannel <- audio.StreamData{
					ID:           "audio_source",
					Data:         chunk,
					RouteSRT:     bool(m.config.AudioSource.Streaming),
					RouteDiscord: bool(m.config.AudioSource.Discord),
				}:
				case <-ctx.Done():
					readErr = nil
					goto waitExit
				}
			}
		}

		if err != nil {
			readErr = err
			break
		}
	}

waitExit:
	// Wait MUST be called only after all reads from StdoutPipe have completed.
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return nil
	}
	if readErr != nil {
		return readErr
	}
	return waitErr
}

func (m *Module) Stop() error {
	log.Println("[AudioSource] Stopping module...")

	m.mu.Lock()
	if !m.running {
		m.mu.Unlock()
		return nil
	}
	cancel := m.cancel
	done := m.done
	m.running = false
	m.cancel = nil
	m.done = nil
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			log.Println("[AudioSource] Timed out waiting for ingest loop to exit.")
		}
	}

	log.Println("[AudioSource] Stopped successfully.")
	return nil
}
