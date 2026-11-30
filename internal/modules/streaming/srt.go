package streaming

import (
	"log"
	"os"
	"os/exec"
	"sync"
	"time"

	"VLX_ChatBridge/internal/core/config"
)

type SRTManager struct {
	cfg      *config.Config
	inChan   <-chan []byte
	mu       sync.Mutex
	cmd      *exec.Cmd
	stopChan chan struct{}
	stopOnce sync.Once
}

func NewSRTManager(cfg *config.Config, inChan <-chan []byte) *SRTManager {
	return &SRTManager{
		cfg:      cfg,
		inChan:   inChan,
		stopChan: make(chan struct{}),
	}
}

func (s *SRTManager) Start() error {
	log.Println("[Streaming] SRT manager starting...")

	if !s.cfg.Streaming.Enable {
		log.Println("[Streaming] Streaming module is disabled. SRT manager will not start.")
		return nil
	}

	go s.runSupervisionLoop()
	return nil
}

func (s *SRTManager) runSupervisionLoop() {
	for {
		select {
		case <-s.stopChan:
			return
		default:
		}

		err := s.runOnce()
		select {
		case <-s.stopChan:
			return
		default:
		}

		log.Printf("[Streaming] ffmpeg process exited (%v); restarting in 2s...", err)
		select {
		case <-s.stopChan:
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (s *SRTManager) runOnce() error {
	bitrate := s.cfg.Streaming.Bitrate
	if bitrate == "" {
		bitrate = "128k"
	}

	cmd := exec.Command("ffmpeg",
		"-f", "s16le",
		"-ar", "48000",
		"-ac", "2",
		"-i", "pipe:0",
		"-map", "0:a",
		"-c:a", "libopus",
		"-b:a", bitrate,
		"-f", "fifo",
		"-fifo_format", "mpegts",
		"-drop_pkts_on_overflow", "1",
		"-attempt_recovery", "1",
		"-recovery_wait_time", "1",
		s.cfg.Streaming.DestinationURL,
	)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		log.Printf("[Streaming] Failed to create stdin pipe for ffmpeg: %v", err)
		return err
	}

	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		log.Printf("[Streaming] Failed to start ffmpeg: %v", err)
		return err
	}

	s.mu.Lock()
	s.cmd = cmd
	s.mu.Unlock()

	procDone := make(chan error, 1)
	go func() {
		procDone <- cmd.Wait()
	}()

	defer func() {
		_ = stdin.Close()
		s.mu.Lock()
		if s.cmd == cmd {
			s.cmd = nil
		}
		s.mu.Unlock()
	}()

	for {
		select {
		case err := <-procDone:
			return err
		case chunk, ok := <-s.inChan:
			if !ok {
				_ = stdin.Close()
				return <-procDone
			}
			if _, err := stdin.Write(chunk); err != nil {
				log.Printf("[Streaming] Error writing to ffmpeg stdin: %v", err)
				_ = stdin.Close()
				return <-procDone
			}
		case <-s.stopChan:
			_ = stdin.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Signal(os.Interrupt)
			}
			select {
			case err := <-procDone:
				return err
			case <-time.After(2 * time.Second):
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				return <-procDone
			}
		}
	}
}

func (s *SRTManager) Stop() error {
	log.Println("[Streaming] SRT manager stopping...")
	s.stopOnce.Do(func() {
		close(s.stopChan)
		s.mu.Lock()
		cmd := s.cmd
		s.mu.Unlock()
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Signal(os.Interrupt)
		}
	})
	return nil
}
