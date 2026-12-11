package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/nextster/telegram-bridge/internal/monitor"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestServerRejectsMissingToken(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	response := httptest.NewRecorder()
	New(Options{VerifyToken: testVerifier(map[string]int64{"secret": testUser}), Accounts: accountsFor(map[int64]Monitor{testUser: &historyReader{}})}).ServeHTTP(response, request)

	if response.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusUnauthorized)
	}
	if got := response.Header().Get("WWW-Authenticate"); got == "" {
		t.Fatal("WWW-Authenticate header is missing")
	}
}

func TestMCPHandshakeAndToolsList(t *testing.T) {
	account := &historyReader{voice: func(_ context.Context, chat string, id int) (monitor.VoiceTranscription, error) {
		if chat != "chat:9" || id != 7 {
			return monitor.VoiceTranscription{}, fmt.Errorf("wrong voice reference: %s/%d", chat, id)
		}
		left := 0
		return monitor.VoiceTranscription{Status: "pending", Text: "partial", TranscriptionID: "42", TrialRemaining: &left}, nil
	}}
	profile := monitor.ProfileUser{UserID: 42, Username: "testuser"}
	date := time.Unix(1700000000, 0).UTC()
	photo := monitor.ProfilePhoto{PhotoID: "9007199254740993", Date: &date, Current: true}
	account.listPhotos = func(_ context.Context, target monitor.ProfileTarget, offset, limit int) (monitor.ProfilePhotoPage, error) {
		if target != (monitor.ProfileTarget{Chat: "chat:9", MessageID: 7}) || offset != 10 || limit != 5 {
			return monitor.ProfilePhotoPage{}, fmt.Errorf("wrong target or cursor")
		}
		return monitor.ProfilePhotoPage{ProfileUser: profile, Current: &photo, Photos: []monitor.ProfilePhoto{photo}}, nil
	}
	original := []byte{0xff, 0xd8, 0x00, 0xff, 0xd9}
	account.getPhoto = func(_ context.Context, target monitor.ProfileTarget, id string) (monitor.ProfilePhotoResult, []byte, error) {
		if target != (monitor.ProfileTarget{Username: "@testuser"}) {
			return monitor.ProfilePhotoResult{}, nil, fmt.Errorf("wrong username")
		}
		if id == "" {
			return monitor.ProfilePhotoResult{ProfileUser: profile, Status: "unavailable"}, nil, nil
		}
		if id != photo.PhotoID {
			return monitor.ProfilePhotoResult{}, nil, fmt.Errorf("photo ID changed")
		}
		return monitor.ProfilePhotoResult{ProfileUser: profile, Status: "available", Photo: &photo}, original, nil
	}
	httpServer := httptest.NewServer(New(Options{VerifyToken: testVerifier(map[string]int64{"secret": testUser}), Accounts: accountsFor(map[int64]Monitor{testUser: account})}))
	defer httpServer.Close()

	baseTransport := http.DefaultTransport
	httpClient := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		clone := request.Clone(request.Context())
		clone.Header.Set("Authorization", "Bearer secret")
		return baseTransport.RoundTrip(clone)
	})}
	client := mcp.NewClient(&mcp.Implementation{Name: "telegram-bridge-test", Version: "1.0.0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             httpServer.URL,
		HTTPClient:           httpClient,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer session.Close()

	result, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	if len(result.Tools) != 6 {
		t.Fatalf("tool count = %d, want 6", len(result.Tools))
	}
	page, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "telegram_list_profile_photos", Arguments: map[string]any{"chat": "chat:9", "message_id": 7, "offset": 10, "limit": 5}})
	if err != nil || page.IsError {
		t.Fatalf("list photos: %+v %v", page, err)
	}
	fields := page.StructuredContent.(map[string]any)
	current := fields["current"].(map[string]any)
	if fields["user_id"] != float64(42) || fields["username"] != "testuser" || current["photo_id"] != photo.PhotoID || current["date"] != date.Format(time.RFC3339) {
		t.Fatalf("bad profile metadata: %+v", fields)
	}
	get := &mcp.CallToolParams{Name: "telegram_get_profile_photo", Arguments: map[string]any{"username": "@testuser", "photo_id": current["photo_id"]}}
	got, err := session.CallTool(t.Context(), get)
	if err != nil || got.IsError || len(got.Content) != 2 || got.StructuredContent.(map[string]any)["status"] != "available" {
		t.Fatalf("get photo: %+v %v", got, err)
	}
	block := got.Content[1].(*mcp.ImageContent)
	if block.MIMEType != "image/jpeg" || !bytes.Equal(block.Data, original) {
		t.Fatal("image block changed the JPEG")
	}
	get.Arguments = map[string]any{"username": "@testuser"}
	missing, err := session.CallTool(t.Context(), get)
	if err != nil || missing.IsError || len(missing.Content) != 1 || missing.StructuredContent.(map[string]any)["status"] != "unavailable" {
		t.Fatalf("unavailable: %+v %v", missing, err)
	}
	voice, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "telegram_transcribe_voice", Arguments: map[string]any{"chat": "chat:9", "message_id": 7}})
	if err != nil || voice.IsError {
		t.Fatalf("native transcription without paid service: %+v, %v", voice, err)
	}
	data := voice.StructuredContent.(map[string]any)
	if data["status"] != "pending" || data["text"] != "partial" || data["trial_remaining"] != float64(0) {
		t.Fatalf("unexpected native transcription response: %v", data)
	}
	foundHistory := false
	for _, tool := range result.Tools {
		if tool.Name == "telegram_transcribe_voice" {
			if a := tool.Annotations; a == nil || a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint {
				t.Fatal("wrong native transcription annotation")
			}
			continue
		}
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Fatalf("tool %q is not marked read-only", tool.Name)
		}
		if tool.Name != "telegram_get_history" {
			continue
		}
		foundHistory = true
		rawSchema, err := json.Marshal(tool.OutputSchema)
		if err != nil {
			t.Fatalf("marshal history output schema: %v", err)
		}
		var schema struct {
			Properties map[string]struct {
				Items struct {
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"items"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(rawSchema, &schema); err != nil {
			t.Fatalf("decode history output schema: %v", err)
		}
		messageProperties := schema.Properties["messages"].Items.Properties
		for _, name := range []string{"reply_to_id", "topic_id", "media_kind", "edited_at", "sender_id", "sender_username"} {
			if _, ok := messageProperties[name]; !ok {
				t.Errorf("history output schema is missing message property %q: %s", name, rawSchema)
			}
		}
	}
	if !foundHistory {
		t.Fatal("telegram_get_history tool is missing")
	}
}

func TestParseDate(t *testing.T) {
	for _, value := range []string{"", "2026-07-18", "2026-07-18T12:30:00Z"} {
		if _, err := parseDate(value); err != nil {
			t.Fatalf("parseDate(%q): %v", value, err)
		}
	}
	if _, err := parseDate("18 July"); err == nil {
		t.Fatal("parseDate accepted invalid input")
	}
}
