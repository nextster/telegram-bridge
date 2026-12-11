package monitor

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/nextster/telegram-bridge/internal/media"
)

func (s *Service) AccountID() int64 {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.authorized || s.api == nil {
		return 0
	}
	return s.userID
}

func (s *Service) Attachment(ctx context.Context, chat string, id int) (media.Attachment, error) {
	a, _, err := s.attachment(ctx, chat, id)
	return a, err
}

func (s *Service) attachment(ctx context.Context, chat string, id int) (media.Attachment, tg.InputFileLocationClass, error) {
	api, userID, peer, err := s.mediaPeer(ctx, chat, id)
	if err != nil {
		return media.Attachment{}, nil, err
	}
	return s.peerAttachment(ctx, api, userID, peer, chat, id)
}

func (s *Service) mediaPeer(ctx context.Context, chat string, id int) (*tg.Client, int64, tg.InputPeerClass, error) {
	if err := media.ValidateReference(chat, id); err != nil {
		return nil, 0, nil, err
	}
	api, userID, err := s.readyAPI()
	if err != nil {
		return nil, 0, nil, media.Retry("telegram_unavailable", 30*time.Second)
	}
	peer, err := s.resolvePeer(ctx, userID, chat)
	if err != nil {
		return nil, 0, nil, media.Fail("unknown_chat")
	}
	return api, userID, peer, nil
}

func peerMessage(ctx context.Context, api *tg.Client, peer tg.InputPeerClass, chat string, id int) (*tg.Message, tg.MessagesMessagesClass, error) {
	ids := []tg.InputMessageClass{&tg.InputMessageID{ID: id}}
	var result tg.MessagesMessagesClass
	var err error
	if ch, ok := peer.(*tg.InputPeerChannel); ok {
		result, err = api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{Channel: &tg.InputChannel{ChannelID: ch.ChannelID, AccessHash: ch.AccessHash}, ID: ids})
	} else {
		result, err = api.MessagesGetMessages(ctx, ids)
	}
	if err != nil {
		return nil, nil, mediaTelegramError(err)
	}
	items, _, _ := messageParts(result)
	for _, item := range items {
		m, ok := item.(*tg.Message)
		if !ok || m.ID != id {
			continue
		}
		pt, pid := peerInfo(m.PeerID)
		// Non-channel IDs are account-wide. Never accept a message from another chat.
		if peerKey(pt, pid) == chat {
			return m, result, nil
		}
	}
	return nil, nil, media.Fail("message_not_found")
}

func (s *Service) peerAttachment(ctx context.Context, api *tg.Client, userID int64, peer tg.InputPeerClass, chat string, id int) (media.Attachment, tg.InputFileLocationClass, error) {
	msg, result, err := peerMessage(ctx, api, peer, chat, id)
	if err != nil {
		return media.Attachment{}, nil, err
	}
	mapped, err := s.messagesFromResult(ctx, userID, result)
	if err != nil {
		return media.Attachment{}, nil, media.Fail("metadata_unavailable")
	}
	var source TelegramMessage
	for _, m := range mapped {
		if m.ID == id && m.Chat.Key == chat {
			source = m
			break
		}
	}
	a, location := attachmentFromMessage(userID, source, msg)
	return a, location, nil
}

func attachmentFromMessage(accountID int64, source TelegramMessage, msg *tg.Message) (media.Attachment, tg.InputFileLocationClass) {
	a := media.Attachment{AccountID: accountID, Chat: source.Chat.Key, MessageID: source.ID, Author: source.Sender, Date: source.Date, ReplyToID: source.ReplyToID, TopicID: source.TopicID, Kind: source.MediaKind}
	if a.Author == "" {
		a.Author = source.Chat.Title
	}
	if source.Chat.Type == "channel" {
		if source.Chat.Username != "" {
			a.MessageURL = fmt.Sprintf("https://t.me/%s/%d", source.Chat.Username, source.ID)
		} else {
			a.MessageURL = fmt.Sprintf("https://t.me/c/%d/%d", source.Chat.ID, source.ID)
		}
	}
	if reply, ok := msg.ReplyTo.(*tg.MessageReplyHeader); ok {
		if p, ok := reply.GetReplyToPeerID(); ok {
			pt, pid := peerInfo(p)
			a.ReplyToChat = peerKey(pt, pid)
		}
	}
	var location tg.InputFileLocationClass
	var identity any
	switch m := msg.Media.(type) {
	case *tg.MessageMediaDocument:
		if ttl, ok := m.GetTTLSeconds(); ok && ttl > 0 {
			return a, nil
		}
		doc, ok := m.Document.(*tg.Document)
		if !ok {
			return a, nil
		}
		a.MIME, a.Size = doc.MimeType, doc.Size
		for _, attr := range doc.Attributes {
			switch v := attr.(type) {
			case *tg.DocumentAttributeAudio:
				a.Duration = float64(v.Duration)
			case *tg.DocumentAttributeVideo:
				a.Duration = v.Duration
			}
		}
		a.Supported = a.Kind == "voice" || a.Kind == "video_note" || ((a.Kind == "document" || a.Kind == "image") && (a.MIME == "image/jpeg" || a.MIME == "image/png" || a.MIME == "image/webp"))
		a.Downloadable = a.Supported || a.Kind == "video"
		if a.Supported && a.Kind == "document" {
			a.Kind = "image"
		}
		location = &tg.InputDocumentFileLocation{ID: doc.ID, AccessHash: doc.AccessHash, FileReference: doc.FileReference}
		identity = []any{"document", doc.ID, doc.Size, doc.MimeType, a.Duration}
	case *tg.MessageMediaPhoto:
		if ttl, ok := m.GetTTLSeconds(); ok && ttl > 0 {
			return a, nil
		}
		photo, ok := m.Photo.(*tg.Photo)
		if !ok {
			return a, nil
		}
		size := largestPhotoSize(photo)
		if size.Type == "" {
			return a, nil
		}
		a.Size = size.Bytes
		a.MIME, a.Supported = "image/jpeg", true
		a.Downloadable = true
		location = &tg.InputPhotoFileLocation{ID: photo.ID, AccessHash: photo.AccessHash, FileReference: photo.FileReference, ThumbSize: size.Type}
		identity = []any{"photo", photo.ID, size.Type, a.Size}
	}
	// Telegram document/photo IDs identify immutable media. Expiring file references
	// and caption edits deliberately do not invalidate a paid recognition result.
	if identity != nil {
		a.Fingerprint = media.Digest(identity)
	}
	return a, location
}

func (s *Service) Download(ctx context.Context, expected media.Attachment, output io.Writer) error {
	current, location, err := s.attachment(ctx, expected.Chat, expected.MessageID)
	if err != nil {
		return err
	}
	if current.AccountID != expected.AccountID || current.Fingerprint != expected.Fingerprint {
		return media.Fail("source_changed")
	}
	if !current.Downloadable || location == nil {
		return media.Fail("unsupported_attachment")
	}
	api, userID, err := s.readyAPI()
	if err != nil {
		return media.Retry("telegram_unavailable", 30*time.Second)
	}
	if userID != expected.AccountID {
		return media.Fail("telegram_account_changed")
	}
	// Use the normal authenticated MTProto download path. An upfront optional
	// getFileHashes request can reject a location that getFile can download.
	// The media store independently verifies length and hashes all cached bytes.
	_, err = downloader.NewDownloader().Download(api, location).Stream(ctx, output)
	if tgerr.Is(err, "FILE_REFERENCE_EXPIRED", "FILE_REFERENCE_INVALID") {
		return media.Retry("telegram_file_reference_expired", time.Second)
	}
	if err != nil {
		return mediaTelegramError(err)
	}
	return nil
}

func mediaTelegramError(err error) error {
	if d, ok := tgerr.AsFloodWait(err); ok {
		return media.Retry("telegram_flood_wait", max(d, time.Second))
	}
	if rpc, ok := tgerr.As(err); ok {
		if rpc.Code >= 500 {
			return media.Retry("telegram_server_error", 15*time.Second)
		}
		switch rpc.Type {
		case "LOCATION_INVALID":
			return media.Fail("telegram_file_location_invalid")
		case "FILE_ID_INVALID":
			return media.Fail("telegram_file_id_invalid")
		case "OFFSET_INVALID", "LIMIT_INVALID":
			return media.Fail("telegram_download_range_invalid")
		}
		return media.Fail("telegram_access_or_message_error")
	}
	return media.Retry("telegram_download_failed", 15*time.Second)
}
