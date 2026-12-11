package mcpserver

import (
	"context"
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/nextster/telegram-bridge/internal/monitor"
)

type listProfilePhotosInput struct {
	monitor.ProfileTarget
	Offset int `json:"offset,omitempty" jsonschema:"Start at zero, then pass next_offset from the previous page"`
	Limit  int `json:"limit,omitempty" jsonschema:"Page size from 1 to 100, default 20"`
}

type getProfilePhotoInput struct {
	monitor.ProfileTarget
	PhotoID string `json:"photo_id,omitempty" jsonschema:"Exact decimal string returned by telegram_list_profile_photos. Omit for the current photo."`
}

func (s *Server) listProfilePhotos(ctx context.Context, req *mcp.CallToolRequest, in listProfilePhotosInput) (*mcp.CallToolResult, monitor.ProfilePhotoPage, error) {
	account, err := s.account(req)
	if err != nil {
		return nil, monitor.ProfilePhotoPage{}, err
	}
	page, err := account.ListProfilePhotos(ctx, in.ProfileTarget, in.Offset, in.Limit)
	return nil, page, err
}

func (s *Server) getProfilePhoto(ctx context.Context, req *mcp.CallToolRequest, in getProfilePhotoInput) (*mcp.CallToolResult, monitor.ProfilePhotoResult, error) {
	account, err := s.account(req)
	if err != nil {
		return nil, monitor.ProfilePhotoResult{}, err
	}
	result, data, err := account.GetProfilePhoto(ctx, in.ProfileTarget, in.PhotoID)
	if err != nil || len(data) == 0 {
		return nil, result, err
	}
	// Supplying an image disables the SDK's automatic text copy of structuredContent.
	metadata, err := json.Marshal(result)
	if err != nil {
		return nil, result, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{
		&mcp.TextContent{Text: string(metadata)},
		&mcp.ImageContent{Data: data, MIMEType: "image/jpeg"},
	}}, result, nil
}
