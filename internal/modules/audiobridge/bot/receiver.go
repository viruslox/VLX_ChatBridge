package bot

import (
	"bytes"
	"encoding/binary"
	"log"
	"sync"

	"VLX_ChatBridge/internal/core/audio"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"
	"gopkg.in/hraban/opus.v2"
)

type DiscordOpusReceiver struct {
	mu                     sync.Mutex
	decoders               map[snowflake.ID]*opus.Decoder
	configDiscordStreaming bool
	excludedUsers          map[string]struct{}
}

func NewDiscordOpusReceiver(discordStreamingEnabled bool, excludedUsersList []string) *DiscordOpusReceiver {
	excludedMap := make(map[string]struct{})
	for _, id := range excludedUsersList {
		excludedMap[id] = struct{}{}
	}
	return &DiscordOpusReceiver{
		decoders:               make(map[snowflake.ID]*opus.Decoder),
		configDiscordStreaming: discordStreamingEnabled,
		excludedUsers:          excludedMap,
	}
}

func (r *DiscordOpusReceiver) ReceiveOpusFrame(userID snowflake.ID, packet *voice.Packet) error {
	if !r.configDiscordStreaming {
		return nil
	}

	if _, excluded := r.excludedUsers[userID.String()]; excluded {
		return nil
	}

	// Opus packets from Discord are typically 20ms at 48kHz stereo = 960 samples per channel = 1920 samples total.
	pcm := make([]int16, 1920)

	// Opus decoders are stateful per stream and not thread-safe: maintain one decoder per user under r.mu.
	r.mu.Lock()
	dec, ok := r.decoders[userID]
	if !ok {
		var err error
		dec, err = opus.NewDecoder(48000, 2)
		if err != nil {
			r.mu.Unlock()
			log.Printf("[AudioBridge] Failed to create Opus decoder for user %s: %v", userID, err)
			return err
		}
		r.decoders[userID] = dec
	}
	n, err := dec.Decode(packet.Opus, pcm)
	r.mu.Unlock()
	if err != nil {
		return err
	}

	// n is the number of samples per channel. For stereo, total samples = n * 2
	totalSamples := n * 2

	// Convert int16 PCM to byte slice (little endian)
	buf := new(bytes.Buffer)
	err = binary.Write(buf, binary.LittleEndian, pcm[:totalSamples])
	if err != nil {
		return err
	}

	audio.PCMChannel <- audio.StreamData{
		ID:           "discord_" + userID.String(),
		Data:         buf.Bytes(),
		RouteSRT:     true, // Send Discord voice to streaming mixer
		RouteDiscord: false, // DO NOT send it back to Discord
	}

	return nil
}

func (r *DiscordOpusReceiver) CleanupUser(userID snowflake.ID) {
	r.mu.Lock()
	delete(r.decoders, userID)
	r.mu.Unlock()
}

func (r *DiscordOpusReceiver) Close() {
	r.mu.Lock()
	clear(r.decoders)
	r.mu.Unlock()
}

type DiscordPCMSender struct {
	encoder *opus.Encoder
	outChan <-chan []byte
}

func NewDiscordPCMSender(outChan <-chan []byte) *DiscordPCMSender {
	encoder, err := opus.NewEncoder(48000, 2, opus.AppAudio)
	if err != nil {
		log.Printf("[AudioBridge] Failed to create Opus encoder: %v", err)
		return &DiscordPCMSender{outChan: outChan}
	}
	return &DiscordPCMSender{
		encoder: encoder,
		outChan: outChan,
	}
}

func (s *DiscordPCMSender) ProvideOpusFrame() ([]byte, error) {
	if s.encoder == nil {
		return nil, nil // Return empty if encoder is missing
	}

	select {
	case pcmData := <-s.outChan:
		// Convert byte slice to int16 slice
		if len(pcmData)%2 != 0 {
			return nil, nil // Invalid size
		}

		samples := len(pcmData) / 2
		pcm := make([]int16, samples)

		buf := bytes.NewReader(pcmData)
		if err := binary.Read(buf, binary.LittleEndian, &pcm); err != nil {
			return nil, err
		}

		opusData := make([]byte, 1000)
		n, err := s.encoder.Encode(pcm, opusData)
		if err != nil {
			return nil, err
		}

		return opusData[:n], nil
	default:
		return nil, nil // return empty byte slice
	}
}

func (s *DiscordPCMSender) Close() {
}
