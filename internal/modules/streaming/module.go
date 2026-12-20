package streaming

import (
	"log"
	"sync"

	"VLX_ChatBridge/internal/core/audio"
	"VLX_ChatBridge/internal/core/config"
	"VLX_ChatBridge/internal/core/module"
)

type Module struct {
	config     *config.Config
	controller module.Controller
	mu         sync.Mutex
	srtMixer   *audio.Mixer
	srt        *SRTManager
}

func NewModule(cfg *config.Config, ctrl module.Controller) *Module {
	return &Module{
		config:     cfg,
		controller: ctrl,
	}
}

func (m *Module) Start() error {
	log.Println("[Streaming] Starting module...")

	if !bool(m.config.Streaming.Enable) {
		log.Println("[Streaming] Streaming is disabled in config; leaving SRT mixer dormant.")
		return nil
	}

	srtOutChan := make(chan []byte, 1024)

	mixer := audio.NewMixer("SRT", m.config.Streaming.Volume, true, audio.SRTChannel, srtOutChan)
	if err := mixer.Start(); err != nil {
		log.Printf("[Streaming] SRT Mixer start error: %v", err)
	}

	srtMgr := NewSRTManager(m.config, srtOutChan)
	if err := srtMgr.Start(); err != nil {
		log.Printf("[Streaming] SRT manager start error: %v", err)
	}

	m.mu.Lock()
	m.srtMixer = mixer
	m.srt = srtMgr
	m.mu.Unlock()

	log.Println("[Streaming] Started successfully.")
	return nil
}

func (m *Module) Stop() error {
	log.Println("[Streaming] Stopping module...")

	m.mu.Lock()
	srtMgr := m.srt
	mixer := m.srtMixer
	m.srt = nil
	m.srtMixer = nil
	m.mu.Unlock()

	if srtMgr != nil {
		srtMgr.Stop()
	}

	if mixer != nil {
		mixer.Stop()
	}

	log.Println("[Streaming] Stopped successfully.")
	return nil
}

func (m *Module) Name() string {
	return "Streaming"
}

// SetVolume dynamically updates the live SRT audio mixer volume (0..100).
func (m *Module) SetVolume(v int) {
	m.mu.Lock()
	mixer := m.srtMixer
	m.mu.Unlock()
	if mixer != nil {
		mixer.SetVolume(v)
	}
}
