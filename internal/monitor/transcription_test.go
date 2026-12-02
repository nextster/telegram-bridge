package monitor

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/nextster/telegram-bridge/internal/config"
)

type voiceRPC struct {
	message    *tg.Message
	lookupErr  error
	transcribe func() (tg.MessagesTranscribedAudio, error)
	calls      atomic.Int32
}

func (r *voiceRPC) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	switch request := input.(type) {
	case *tg.MessagesGetMessagesRequest:
		if r.lookupErr != nil {
			return r.lookupErr
		}
		output.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{Messages: []tg.MessageClass{r.message}}
	case *tg.MessagesTranscribeAudioRequest:
		if peer, ok := request.Peer.(*tg.InputPeerChat); !ok || peer.ChatID != 9 || request.MsgID != 7 {
			return errors.New("unexpected peer or message ID")
		}
		r.calls.Add(1)
		reply, err := r.transcribe()
		*output.(*tg.MessagesTranscribedAudio) = reply
		return err
	default:
		return errors.New("native transcription attempted an unexpected RPC")
	}
	return nil
}

func voiceFixture() (*Service, *voiceRPC) {
	audio := &tg.DocumentAttributeAudio{Duration: 12}
	audio.SetVoice(true)
	voice := &tg.MessageMediaDocument{}
	voice.SetDocument(&tg.Document{ID: 123, Size: 400, MimeType: "audio/ogg", Attributes: []tg.DocumentAttributeClass{audio}})
	rpc := &voiceRPC{message: &tg.Message{ID: 7, PeerID: &tg.PeerChat{ChatID: 9}, Media: voice}}
	s := &Service{cfg: config.Config{TelegramAPIID: 1, TelegramAPIHash: "fake"}, api: tg.NewClient(rpc), authorized: true, userID: 1, handler: NewHandler(nil, nil)}
	return s, rpc
}

func TestVoiceTranscriptionUpdatesAndReuse(t *testing.T) {
	ctx := context.Background()
	s, rpc := voiceFixture()
	const transcriptionID = 9007199254740993
	rpc.transcribe = func() (tg.MessagesTranscribedAudio, error) {
		reply := tg.MessagesTranscribedAudio{Pending: true, TranscriptionID: transcriptionID, Text: "initial"}
		reply.SetTrialRemainsNum(0)
		reply.SetTrialRemainsUntilDate(1800000000)
		return reply, nil
	}
	assertResult := func(status, text string) {
		t.Helper()
		result, err := s.TranscribeVoice(ctx, "chat:9", 7)
		if err != nil || result.Status != status || result.Text != text || result.TranscriptionID != "9007199254740993" || result.Source.MessageID != 7 {
			t.Fatalf("got %+v, %v; want %s %q", result, err, status, text)
		}
		if result.TrialRemaining == nil || *result.TrialRemaining != 0 || result.TrialResetAt == nil || result.TrialResetAt.Unix() != 1800000000 {
			t.Fatalf("quota missing: %+v", result)
		}
	}
	update := func(chatID, transcriptID int64, pending bool, text string) {
		t.Helper()
		err := s.handler.Handle(ctx, &tg.UpdateShort{Update: &tg.UpdateTranscribedAudio{Peer: &tg.PeerChat{ChatID: chatID}, MsgID: 7, TranscriptionID: transcriptID, Pending: pending, Text: text}})
		if err != nil {
			t.Fatal(err)
		}
	}
	assertResult("pending", "initial")
	update(8, transcriptionID, false, "wrong chat")
	update(9, transcriptionID-1, false, "wrong transcription")
	assertResult("pending", "initial")
	update(9, transcriptionID, true, "partial")
	assertResult("pending", "partial")
	update(9, transcriptionID, false, "complete result")
	update(9, transcriptionID, true, "late partial")
	assertResult("succeeded", "complete result")
	if rpc.calls.Load() != 1 {
		t.Fatalf("sent %d transcription requests", rpc.calls.Load())
	}

	rpc.lookupErr = &tgerr.Error{Code: 403, Type: "CHAT_FORBIDDEN"}
	if _, err := s.TranscribeVoice(ctx, "chat:9", 7); err == nil || err.Error() != "telegram_access_or_message_error" {
		t.Fatalf("cached transcription bypassed access check: %v", err)
	}
	rpc.lookupErr = nil
	rpc.message.Media.(*tg.MessageMediaDocument).SetTTLSeconds(10)
	if _, err := s.TranscribeVoice(ctx, "chat:9", 7); err == nil || err.Error() != "unsupported_attachment" {
		t.Fatalf("ephemeral voice accepted: %v", err)
	}
	if rpc.calls.Load() != 1 {
		t.Fatal("transcription requested after access or eligibility failure")
	}
}

func TestVoiceTranscriptionEarlyUpdateAndConcurrentCalls(t *testing.T) {
	s, rpc := voiceFixture()
	ctx := context.Background()
	rpc.transcribe = func() (tg.MessagesTranscribedAudio, error) {
		err := s.handler.Handle(ctx, &tg.UpdatesCombined{Updates: []tg.UpdateClass{
			&tg.UpdateTranscribedAudio{Peer: &tg.PeerChat{ChatID: 9}, MsgID: 7, TranscriptionID: 11, Text: "final"},
		}})
		return tg.MessagesTranscribedAudio{Pending: true, TranscriptionID: 11, Text: "initial"}, err
	}
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			result, err := s.TranscribeVoice(ctx, "chat:9", 7)
			if err != nil || result.Status != "succeeded" || result.Text != "final" || result.TrialRemaining != nil || result.TrialResetAt != nil {
				t.Errorf("early final update lost: %+v, %v", result, err)
			}
		})
	}
	group.Wait()
	if rpc.calls.Load() != 1 {
		t.Fatalf("sent %d concurrent transcription requests", rpc.calls.Load())
	}
}

func TestVoiceTranscriptionTelegramErrors(t *testing.T) {
	for _, test := range []struct{ rpc, code string }{
		{"PREMIUM_ACCOUNT_REQUIRED", "telegram_premium_required"},
		{"MSG_VOICE_TOO_LONG", "telegram_voice_too_long"},
		{"CHANNEL_PRIVATE", "telegram_access_or_message_error"},
		{"TRANSCRIPTION_FAILED", "telegram_transcription_failed"},
		{"FLOOD_WAIT_30", "telegram_flood_wait: retry in 30s"},
	} {
		t.Run(test.rpc, func(t *testing.T) {
			s, rpc := voiceFixture()
			rpc.transcribe = func() (tg.MessagesTranscribedAudio, error) {
				return tg.MessagesTranscribedAudio{}, tgerr.New(400, test.rpc)
			}
			if _, err := s.TranscribeVoice(context.Background(), "chat:9", 7); err == nil || err.Error() != test.code {
				t.Fatalf("got %v; want %s", err, test.code)
			}
		})
	}
}

func TestVoiceTranscriptionRefreshesStalePending(t *testing.T) {
	s, rpc := voiceFixture()
	rpc.transcribe = func() (tg.MessagesTranscribedAudio, error) {
		return tg.MessagesTranscribedAudio{Pending: rpc.calls.Load() == 1, TranscriptionID: 11, Text: "voice"}, nil
	}
	ctx := context.Background()
	if result, err := s.TranscribeVoice(ctx, "chat:9", 7); err != nil || result.Status != "pending" {
		t.Fatalf("first call = %+v, %v", result, err)
	}
	s.handler.transcriptions.entries[voiceReference{"chat:9", 7}].expiresAt = time.Now().Add(-time.Second)
	if result, err := s.TranscribeVoice(ctx, "chat:9", 7); err != nil || result.Status != "succeeded" || rpc.calls.Load() != 2 {
		t.Fatalf("pending result did not recover: %+v, %v", result, err)
	}
}
