package monitor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/nextster/telegram-bridge/internal/config"
)

const oldPhotoID = 9007199254740993

type profileRPC struct {
	message  *tg.Message
	resolved tg.ContactsResolvedPeer
	full     tg.UsersUserFull
	page     tg.PhotosPhotosClass
	data     []byte
	lookup   *tg.PhotosGetUserPhotosRequest
	location *tg.InputPhotoFileLocation
	calls    int
}

func (r *profileRPC) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	r.calls++
	switch req := input.(type) {
	case *tg.ContactsResolveUsernameRequest:
		if req.Username != "testuser" {
			return errors.New("expected exact username without @")
		}
		*output.(*tg.ContactsResolvedPeer) = r.resolved
	case *tg.MessagesGetMessagesRequest:
		output.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{
			Messages: []tg.MessageClass{r.message},
			Users:    []tg.UserClass{&tg.User{ID: 42, Min: true, AccessHash: 123}},
		}
	case *tg.UsersGetFullUserRequest:
		switch user := req.ID.(type) {
		case *tg.InputUser:
			if user.UserID != 42 || user.AccessHash != 99 {
				return errors.New("wrong resolved user")
			}
		case *tg.InputUserFromMessage:
			peer, ok := user.Peer.(*tg.InputPeerChat)
			if !ok || peer.ChatID != 9 || user.MsgID != 7 || user.UserID != 42 {
				return errors.New("wrong message author")
			}
		default:
			return errors.New("unexpected input user")
		}
		*output.(*tg.UsersUserFull) = r.full
	case *tg.PhotosGetUserPhotosRequest:
		r.lookup = req
		output.(*tg.PhotosPhotosBox).Photos = r.page
	case *tg.UploadGetFileRequest:
		r.location = req.Location.(*tg.InputPhotoFileLocation)
		output.(*tg.UploadFileBox).File = &tg.UploadFile{Type: &tg.StorageFileJpeg{}, Bytes: r.data}
	default:
		return fmt.Errorf("unexpected RPC %T", input)
	}
	return nil
}

func profileMonitor(t *testing.T) (*Service, *profileRPC) {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, 12, 12)), nil); err != nil {
		t.Fatal(err)
	}
	makePhoto := func(id int64, date int) *tg.Photo {
		return &tg.Photo{ID: id, Date: date, AccessHash: 66, FileReference: []byte("private"), Sizes: []tg.PhotoSizeClass{
			&tg.PhotoStrippedSize{}, &tg.PhotoSize{Type: "a", W: 5, H: 5, Size: 20},
			&tg.PhotoSizeProgressive{Type: "c", W: 12, H: 12, Sizes: []int{30, buf.Len()}},
		}}
	}
	user := &tg.User{ID: 42, Username: "TestUser"}
	user.SetAccessHash(99)
	users := []tg.UserClass{&tg.User{ID: 100, Username: "other"}, user}
	current := makePhoto(oldPhotoID+1, 1700000000)
	r := &profileRPC{
		message:  &tg.Message{ID: 7, PeerID: &tg.PeerChat{ChatID: 9}, FromID: &tg.PeerUser{UserID: 42}, FwdFrom: tg.MessageFwdHeader{FromID: &tg.PeerUser{UserID: 100}}},
		resolved: tg.ContactsResolvedPeer{Peer: &tg.PeerUser{UserID: 42}, Users: users},
		full:     tg.UsersUserFull{FullUser: tg.UserFull{ID: 42, ProfilePhoto: current}, Users: users},
		page:     &tg.PhotosPhotos{Photos: []tg.PhotoClass{makePhoto(oldPhotoID, 1600000000)}},
		data:     buf.Bytes(),
	}
	return &Service{cfg: config.Config{TelegramAPIID: 1, TelegramAPIHash: "fixture"}, api: tg.NewClient(r), authorized: true, userID: 1}, r
}

func TestProfilePhotoHistoryMatchesCurrentIDAndRawOffsets(t *testing.T) {
	s, r := profileMonitor(t)
	target := ProfileTarget{Chat: "chat:9", MessageID: 7}
	old := r.page.GetPhotos()[0]
	r.page = &tg.PhotosPhotosSlice{Count: 4, Photos: []tg.PhotoClass{old, &tg.PhotoEmpty{}, r.full.FullUser.ProfilePhoto}}
	page, err := s.ListProfilePhotos(t.Context(), target, 0, 3)
	if err != nil || page.UserID != 42 || page.Username != "TestUser" || page.Current == nil || len(page.Photos) != 2 || !page.HasMore || page.NextOffset != 3 {
		t.Fatalf("first page: %+v, %v", page, err)
	}
	if page.Photos[0].Current || page.Photos[0].PhotoID != "9007199254740993" || page.Photos[0].Date == nil || !page.Photos[0].Date.Equal(time.Unix(1600000000, 0)) || !page.Photos[1].Current || page.Current.PhotoID != page.Photos[1].PhotoID {
		t.Fatalf("incorrect identity, current flag or date: %+v", page)
	}
	if _, ok := r.lookup.UserID.(*tg.InputUserFromMessage); !ok || r.lookup.Limit != 3 || r.location != nil {
		t.Fatal("history did not use the message reference or fetched image bytes")
	}
	r.page = &tg.PhotosPhotosSlice{Count: 4, Photos: []tg.PhotoClass{&tg.Photo{ID: 2}}}
	last, err := s.ListProfilePhotos(t.Context(), target, page.NextOffset, 3)
	if err != nil || r.lookup.Offset != 3 || last.HasMore || last.NextOffset != 0 || len(last.Photos) != 1 || last.Photos[0].Date != nil {
		t.Fatalf("end of history or missing date: %+v, %v", last, err)
	}
}

func TestProfilePhotoCurrentAndExactOriginal(t *testing.T) {
	s, r := profileMonitor(t)
	target := ProfileTarget{Username: "@testuser"}
	current, data, err := s.GetProfilePhoto(t.Context(), target, "")
	if err != nil || current.UserID != 42 || current.Username != "TestUser" || current.Photo == nil || !current.Photo.Current || current.Photo.Date.UTC().Unix() != 1700000000 || current.SHA256 != fmt.Sprintf("%x", sha256.Sum256(r.data)) || !bytes.Equal(data, r.data) || r.lookup != nil || r.location.ID != oldPhotoID+1 {
		t.Fatalf("current photo: %+v %v", current, err)
	}
	result, data, err := s.GetProfilePhoto(t.Context(), ProfileTarget{Chat: "chat:9", MessageID: 7}, "9007199254740993")
	if err != nil || result.Photo == nil || result.Photo.Current || result.Photo.PhotoID != "9007199254740993" || !bytes.Equal(data, r.data) || r.location.ID != oldPhotoID || r.location.ThumbSize != "c" || r.location.AccessHash != 66 || string(r.location.FileReference) != "private" {
		t.Fatalf("selected photo: %+v %v", result, err)
	}
	if r.lookup.MaxID != oldPhotoID || r.lookup.Offset != -1 || r.lookup.Limit != 1 {
		t.Fatal("did not re-fetch the selected photo by ID")
	}
	r.location = nil
	r.full.FullUser.ProfilePhoto = nil
	r.full.FullUser.PersonalPhoto = r.page.GetPhotos()[0]
	r.full.FullUser.FallbackPhoto = &tg.Photo{ID: 10}
	for _, id := range []string{"", "123"} {
		missing, data, err := s.GetProfilePhoto(t.Context(), target, id)
		if err != nil || missing.Status != "unavailable" || missing.UserID != 42 || missing.Photo != nil || data != nil || r.location != nil {
			t.Fatalf("substituted missing photo: %+v %v", missing, err)
		}
	}
}

func TestProfilePhotoRejectsAmbiguousOrUnrelatedReferences(t *testing.T) {
	s, r := profileMonitor(t)
	target := ProfileTarget{Username: "testuser"}
	for _, bad := range []ProfileTarget{{}, {Username: "t.me/testuser"}, {Username: "testuser", Chat: "chat:9", MessageID: 7}, {Chat: "chat:9"}, {MessageID: 7}} {
		if _, _, err := s.GetProfilePhoto(t.Context(), bad, ""); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	for _, id := range []string{"0", "1e6", "-1", "+2", "03", "9223372036854775808"} {
		if _, _, err := s.GetProfilePhoto(t.Context(), target, id); err == nil {
			t.Fatalf("accepted %q", id)
		}
	}
	if _, err := s.ListProfilePhotos(t.Context(), target, -1, 10); err == nil {
		t.Fatal("accepted a negative offset")
	}
	if _, err := s.ListProfilePhotos(t.Context(), target, 0, 101); err == nil || r.calls != 0 {
		t.Fatal("invalid reference reached Telegram")
	}
	r.resolved.Peer = &tg.PeerChannel{ChannelID: 42}
	r.message.FromID = &tg.PeerChannel{ChannelID: 42}
	for _, bad := range []ProfileTarget{target, {Chat: "chat:9", MessageID: 7}, {Chat: "chat:8", MessageID: 7}, {Chat: "chat:9", MessageID: 8}} {
		if _, _, err := s.GetProfilePhoto(t.Context(), bad, ""); err == nil || r.location != nil {
			t.Fatalf("accepted non-user or unrelated message %+v", bad)
		}
	}
	r.resolved.Peer = &tg.PeerUser{UserID: 42}
	r.full.FullUser.ID = 100
	if _, _, err := s.GetProfilePhoto(t.Context(), target, ""); err == nil || r.location != nil {
		t.Fatal("accepted a different user's profile")
	}
}

func TestProfilePhotoChecksActiveUsername(t *testing.T) {
	s, r := profileMonitor(t)
	target := ProfileTarget{Username: "@testuser"}
	user := &tg.User{ID: 42, Username: "newname", Usernames: []tg.Username{{Username: "TestUser"}}}
	r.full.Users = []tg.UserClass{user}
	if _, _, err := s.GetProfilePhoto(t.Context(), target, ""); err == nil || r.location != nil {
		t.Fatal("accepted a stale username")
	}
	user.Usernames[0].Active = true
	page, err := s.ListProfilePhotos(t.Context(), target, 0, 0)
	if err != nil || page.Username != "newname" || page.UserID != 42 || r.lookup.Limit != 20 {
		t.Fatalf("active alias or default pagination: %+v %v", page, err)
	}
}

func TestProfilePhotoChecksDownload(t *testing.T) {
	s, r := profileMonitor(t)
	target := ProfileTarget{Username: "testuser"}
	original := r.data
	for _, data := range [][]byte{original[:len(original)-1], append(original, 0), make([]byte, len(original))} {
		r.data = data
		if _, b, err := s.GetProfilePhoto(t.Context(), target, ""); err == nil || b != nil {
			t.Fatal("invalid JPEG returned")
		}
	}
	r.location = nil
	r.full.FullUser.ProfilePhoto.(*tg.Photo).Sizes = []tg.PhotoSizeClass{&tg.PhotoSize{Type: "c", Size: 5 << 20}}
	if _, _, err := s.GetProfilePhoto(t.Context(), target, ""); err == nil || r.location != nil {
		t.Fatal("oversized image downloaded")
	}
}
