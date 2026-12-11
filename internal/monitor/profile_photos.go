package monitor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"image/jpeg"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/nextster/telegram-bridge/internal/media"
)

type ProfileTarget struct {
	Username  string `json:"username,omitempty" jsonschema:"Exact Telegram username with or without @. Omit when using a message."`
	Chat      string `json:"chat,omitempty" jsonschema:"Exact chat key of the author's message. Requires message_id instead of username."`
	MessageID int    `json:"message_id,omitempty" jsonschema:"Exact message ID in chat. Uses the sender, not a forwarded author."`
}

type ProfileUser struct {
	UserID   int64  `json:"user_id"`
	Username string `json:"username,omitempty"`
}

type ProfilePhoto struct {
	PhotoID string     `json:"photo_id" jsonschema:"Telegram photo ID as a decimal string"`
	Date    *time.Time `json:"date,omitempty" jsonschema:"Telegram upload time in UTC when known"`
	Current bool       `json:"current"`
	Width   int        `json:"width"`
	Height  int        `json:"height"`
	Size    int64      `json:"size_bytes"`
}

type ProfilePhotoPage struct {
	ProfileUser
	Current    *ProfilePhoto  `json:"current,omitempty"`
	Photos     []ProfilePhoto `json:"photos"`
	HasMore    bool           `json:"has_more"`
	NextOffset int            `json:"next_offset,omitempty"`
}

type ProfilePhotoResult struct {
	ProfileUser
	Status string        `json:"status" jsonschema:"available or unavailable"`
	Photo  *ProfilePhoto `json:"photo,omitempty"`
	SHA256 string        `json:"sha256,omitempty"`
}

type profileSource struct {
	ProfileUser
	api     *tg.Client
	input   tg.InputUserClass
	current *tg.Photo
}

var usernamePattern = regexp.MustCompile(`^@?[a-zA-Z0-9_]{1,32}$`)

func profileUsername(user *tg.User) string {
	if user.Username != "" {
		return user.Username
	}
	for _, name := range user.Usernames {
		if name.Active {
			return name.Username
		}
	}
	return ""
}

func hasUsername(user *tg.User, name string) bool {
	if strings.EqualFold(user.Username, name) {
		return true
	}
	for _, alias := range user.Usernames {
		if alias.Active && strings.EqualFold(alias.Username, name) {
			return true
		}
	}
	return false
}

func (s *Service) resolveProfile(ctx context.Context, target ProfileTarget) (profileSource, error) {
	var p profileSource
	var err error
	var user *tg.User
	if target.Username != "" {
		if target.Chat != "" || target.MessageID != 0 || !usernamePattern.MatchString(target.Username) {
			return p, media.Fail("invalid_profile_target")
		}
		p.api, _, err = s.readyAPI()
		if err != nil {
			return p, err
		}
		target.Username = strings.TrimPrefix(target.Username, "@")
		resolved, err := p.api.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: target.Username})
		if err != nil {
			if tgerr.Is(err, "USERNAME_INVALID", "USERNAME_NOT_OCCUPIED") {
				return p, media.Fail("username_not_found")
			}
			return p, mediaTelegramError(err)
		}
		peer, ok := resolved.Peer.(*tg.PeerUser)
		if !ok {
			return p, media.Fail("profile_target_not_user")
		}
		p.UserID = peer.UserID
		user = resolved.MapUsers().UserToMap()[p.UserID]
	} else {
		var peer tg.InputPeerClass
		p.api, _, peer, err = s.mediaPeer(ctx, target.Chat, target.MessageID)
		if err != nil {
			return p, err
		}
		msg, result, err := peerMessage(ctx, p.api, peer, target.Chat, target.MessageID)
		if err != nil {
			return p, err
		}
		from, ok := msg.FromID.(*tg.PeerUser)
		if !ok {
			return p, media.Fail("message_sender_not_user")
		}
		p.UserID = from.UserID
		_, _, users := messageParts(result)
		user = tg.UserClassArray(users).UserToMap()[p.UserID]
		// A min user has no reusable access hash. Keep the exact message as proof of access.
		p.input = &tg.InputUserFromMessage{Peer: peer, MsgID: msg.ID, UserID: p.UserID}
	}
	if user != nil && user.Self {
		p.input = &tg.InputUserSelf{}
	} else if user != nil && !user.Min && user.AccessHash != 0 {
		p.input = user.AsInput()
	}
	if p.input == nil || p.UserID <= 0 {
		return p, media.Fail("profile_user_unavailable")
	}
	full, err := p.api.UsersGetFullUser(ctx, p.input)
	if err != nil {
		return p, mediaTelegramError(err)
	}
	user = full.MapUsers().UserToMap()[p.UserID]
	if full.FullUser.ID != p.UserID || user == nil {
		return p, media.Fail("profile_user_unavailable")
	}
	if target.Username != "" && !hasUsername(user, target.Username) {
		return p, media.Fail("profile_username_changed")
	}
	p.Username = profileUsername(user)
	// Only the actual profile photo. Never substitute a contact override, fallback, or old photo.
	p.current, _ = full.FullUser.ProfilePhoto.(*tg.Photo)
	return p, nil
}

func (p profileSource) describe(photo *tg.Photo) ProfilePhoto {
	size := largestPhotoSize(photo)
	info := ProfilePhoto{
		PhotoID: strconv.FormatInt(photo.ID, 10), Current: p.current != nil && photo.ID == p.current.ID,
		Width: size.W, Height: size.H, Size: size.Bytes,
	}
	if photo.Date > 0 {
		date := unixTime(photo.Date)
		info.Date = &date
	}
	return info
}

func (s *Service) ListProfilePhotos(ctx context.Context, target ProfileTarget, offset, limit int) (ProfilePhotoPage, error) {
	var page ProfilePhotoPage
	if offset < 0 || offset > math.MaxInt32-maxQueryLimit || limit < 0 || limit > maxQueryLimit {
		return page, media.Fail("invalid_profile_pagination")
	}
	p, err := s.resolveProfile(ctx, target)
	if err != nil {
		return page, err
	}
	result, err := p.api.PhotosGetUserPhotos(ctx, &tg.PhotosGetUserPhotosRequest{
		UserID: p.input, Offset: offset, Limit: normalizeLimit(limit, 20),
	})
	if err != nil {
		return page, mediaTelegramError(err)
	}
	page.ProfileUser = p.ProfileUser
	if p.current != nil {
		current := p.describe(p.current)
		page.Current = &current
	}
	photos := result.GetPhotos()
	page.Photos = make([]ProfilePhoto, 0, len(photos))
	for _, item := range photos {
		if photo, ok := item.(*tg.Photo); ok {
			page.Photos = append(page.Photos, p.describe(photo))
		}
	}
	// Empty Telegram placeholders still consume an offset.
	if slice, ok := result.(*tg.PhotosPhotosSlice); ok && len(photos) > 0 && offset+len(photos) < slice.Count {
		page.HasMore, page.NextOffset = true, offset+len(photos)
	}
	return page, nil
}

func (s *Service) GetProfilePhoto(ctx context.Context, target ProfileTarget, photoID string) (ProfilePhotoResult, []byte, error) {
	var result ProfilePhotoResult
	var id int64
	if photoID != "" {
		var err error
		id, err = strconv.ParseInt(photoID, 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != photoID {
			return result, nil, media.Fail("invalid_photo_id")
		}
	}
	p, err := s.resolveProfile(ctx, target)
	if err != nil {
		return result, nil, err
	}
	result.ProfileUser, result.Status = p.ProfileUser, "unavailable"
	photo := p.current
	if id != 0 && (photo == nil || photo.ID != id) {
		// Telegram's exact file-reference lookup. A removed photo can return a neighbour.
		photos, err := p.api.PhotosGetUserPhotos(ctx, &tg.PhotosGetUserPhotosRequest{
			UserID: p.input, MaxID: id, Offset: -1, Limit: 1,
		})
		if tgerr.Is(err, "PHOTO_ID_INVALID") {
			return result, nil, nil
		}
		if err != nil {
			return result, nil, mediaTelegramError(err)
		}
		if len(photos.GetPhotos()) != 1 {
			return result, nil, nil
		}
		photo, _ = photos.GetPhotos()[0].(*tg.Photo)
	}
	if photo == nil || (id != 0 && photo.ID != id) {
		return result, nil, nil
	}
	size := largestPhotoSize(photo)
	if size.Type == "" || size.Bytes <= 0 {
		return result, nil, nil
	}
	if size.Bytes > 4<<20 {
		return result, nil, media.Fail("profile_photo_size_limit")
	}
	location := &tg.InputPhotoFileLocation{ID: photo.ID, AccessHash: photo.AccessHash, FileReference: photo.FileReference, ThumbSize: size.Type}
	data := make(profileBytes, 0, size.Bytes)
	if _, err := downloader.NewDownloader().Download(p.api, location).Stream(ctx, &data); err != nil {
		return result, nil, mediaTelegramError(err)
	}
	config, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if int64(len(data)) != size.Bytes || err != nil || config.Width != size.W || config.Height != size.H {
		return result, nil, media.Fail("invalid_profile_photo")
	}
	info := p.describe(photo)
	result.Status, result.Photo, result.SHA256 = "available", &info, fmt.Sprintf("%x", sha256.Sum256(data))
	return result, data, nil
}

type profileBytes []byte

func (b *profileBytes) Write(data []byte) (int, error) {
	if len(data) > cap(*b)-len(*b) {
		return 0, media.Fail("profile_photo_size_limit")
	}
	*b = append(*b, data...)
	return len(data), nil
}
