package monitor

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/nextster/telegram-bridge/internal/media"
	"golang.org/x/sync/singleflight"
)

const (
	voiceCacheSize  = 128
	voicePendingTTL = time.Minute
	voiceResultTTL  = 24 * time.Hour
)

type VoiceTranscription struct {
	Status          string           `json:"status" jsonschema:"pending or succeeded"`
	Text            string           `json:"text" jsonschema:"Telegram's current transcript; may be empty while pending"`
	TranscriptionID string           `json:"transcription_id" jsonschema:"Telegram transcription ID as a decimal string"`
	TrialRemaining  *int             `json:"trial_remaining,omitempty"`
	TrialResetAt    *time.Time       `json:"trial_reset_at,omitempty"`
	Source          media.Attachment `json:"source"`
}

type voiceReference struct {
	chat string
	id   int
}

type voiceEntry struct {
	fingerprint string
	reply       tg.MessagesTranscribedAudio
	earlyUpdate *tg.UpdateTranscribedAudio
	expiresAt   time.Time
}

// This cache belongs to one authenticated monitor. It never stores audio bytes.
type voiceTranscriptions struct {
	mu       sync.Mutex
	entries  map[voiceReference]*voiceEntry
	requests singleflight.Group
}

func (s *Service) TranscribeVoice(ctx context.Context, chat string, id int) (VoiceTranscription, error) {
	api, userID, peer, err := s.mediaPeer(ctx, chat, id)
	if err != nil {
		return VoiceTranscription{}, err
	}
	// Recheck access and attachment identity, including for cached transcripts.
	source, _, err := s.peerAttachment(ctx, api, userID, peer, chat, id)
	if err != nil {
		return VoiceTranscription{}, err
	}
	if source.Kind != "voice" || !source.Supported {
		return VoiceTranscription{}, media.Fail("unsupported_attachment")
	}
	current, _, err := s.readyAPI()
	if err != nil || current != api {
		return VoiceTranscription{}, media.Fail("telegram_unavailable")
	}
	reply, err := s.handler.transcriptions.get(ctx, voiceReference{chat, id}, source.Fingerprint, api, peer)
	if err != nil {
		return VoiceTranscription{}, err
	}
	result := VoiceTranscription{Status: "succeeded", Text: reply.Text, TranscriptionID: strconv.FormatInt(reply.TranscriptionID, 10), Source: source}
	if reply.Pending {
		result.Status = "pending"
	}
	if count, ok := reply.GetTrialRemainsNum(); ok {
		result.TrialRemaining = &count
	}
	if reset, ok := reply.GetTrialRemainsUntilDate(); ok && reset > 0 {
		at := time.Unix(int64(reset), 0).UTC()
		result.TrialResetAt = &at
	}
	return result, nil
}

func (c *voiceTranscriptions) get(ctx context.Context, ref voiceReference, fingerprint string, api *tg.Client, peer tg.InputPeerClass) (tg.MessagesTranscribedAudio, error) {
	key := fmt.Sprintf("%s/%d/%s", ref.chat, ref.id, fingerprint)
	result := c.requests.DoChan(key, func() (any, error) {
		return c.request(ctx, ref, fingerprint, api, peer)
	})
	select {
	case <-ctx.Done():
		return tg.MessagesTranscribedAudio{}, ctx.Err()
	case reply := <-result:
		return reply.Val.(tg.MessagesTranscribedAudio), reply.Err
	}
}

func (c *voiceTranscriptions) request(ctx context.Context, ref voiceReference, fingerprint string, api *tg.Client, peer tg.InputPeerClass) (tg.MessagesTranscribedAudio, error) {
	c.mu.Lock()
	entry := c.entries[ref]
	if entry != nil && entry.fingerprint == fingerprint && time.Now().Before(entry.expiresAt) {
		reply := entry.reply
		c.mu.Unlock()
		return reply, nil
	}
	if entry == nil && len(c.entries) == voiceCacheSize {
		var oldest voiceReference
		var expiration time.Time
		for key, item := range c.entries {
			if !item.expiresAt.IsZero() && (expiration.IsZero() || item.expiresAt.Before(expiration)) {
				oldest, expiration = key, item.expiresAt
			}
		}
		if expiration.IsZero() {
			c.mu.Unlock()
			return tg.MessagesTranscribedAudio{}, media.Fail("telegram_transcription_busy")
		}
		delete(c.entries, oldest)
	}
	entry = &voiceEntry{fingerprint: fingerprint}
	if c.entries == nil {
		c.entries = make(map[voiceReference]*voiceEntry)
	}
	c.entries[ref] = entry
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	reply, err := api.MessagesTranscribeAudio(ctx, &tg.MessagesTranscribeAudioRequest{Peer: peer, MsgID: ref.id})
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries[ref] != entry {
		return tg.MessagesTranscribedAudio{}, media.Fail("source_changed")
	}
	if err != nil {
		delete(c.entries, ref)
		return tg.MessagesTranscribedAudio{}, voiceTranscriptionError(err)
	}
	entry.reply = *reply
	entry.expiresAt = time.Now().Add(voiceResultTTL)
	if reply.Pending {
		entry.expiresAt = time.Now().Add(voicePendingTTL)
	}
	if entry.earlyUpdate != nil {
		entry.apply(entry.earlyUpdate)
		entry.earlyUpdate = nil
	}
	return entry.reply, nil
}

func (c *voiceTranscriptions) update(update *tg.UpdateTranscribedAudio) {
	peerType, peerID := peerInfo(update.Peer)
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[voiceReference{peerKey(peerType, peerID), update.MsgID}]
	if entry == nil {
		return
	}
	if entry.expiresAt.IsZero() {
		// The update can arrive before the RPC reply gives us the transcription ID.
		if entry.earlyUpdate == nil || entry.earlyUpdate.Pending || !update.Pending {
			entry.earlyUpdate = update
		}
		return
	}
	entry.apply(update)
}

func (e *voiceEntry) apply(update *tg.UpdateTranscribedAudio) {
	if e.reply.Pending && e.reply.TranscriptionID == update.TranscriptionID {
		e.reply.Pending, e.reply.Text = update.Pending, update.Text
		if !update.Pending {
			e.expiresAt = time.Now().Add(voiceResultTTL)
		}
	}
}

func voiceTranscriptionError(err error) error {
	if wait, ok := tgerr.AsFloodWait(err); ok {
		return fmt.Errorf("telegram_flood_wait: retry in %s", wait)
	}
	switch {
	case tgerr.Is(err, "PREMIUM_ACCOUNT_REQUIRED"):
		return media.Fail("telegram_premium_required")
	case tgerr.Is(err, "MSG_VOICE_TOO_LONG"):
		return media.Fail("telegram_voice_too_long")
	case tgerr.Is(err, "MSG_VOICE_MISSING"):
		return media.Fail("unsupported_attachment")
	case tgerr.Is(err, "TRANSCRIPTION_FAILED"):
		return media.Fail("telegram_transcription_failed")
	}
	if rpc, ok := tgerr.As(err); ok && rpc.Code < 500 {
		return media.Fail("telegram_access_or_message_error")
	}
	return media.Fail("telegram_transcription_unavailable")
}
