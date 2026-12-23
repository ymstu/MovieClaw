package library

import (
	"context"

	"github.com/movieclaw/movieclaw/server/internal/auth"
)

// VisibleIDs returns the libiraries the authenticated principal may browse.
func (s *Service) VisibleIDs(ctx context.Context, p *auth.Principal) (map[int64]bool, error) {
	return s.visibleLibraryIDs(ctx, p)
}

// VisibleIDsForOwner resolves visibility for an owner id where 0 is the admin
// (used by signed playback tokens and the Jellyfin compatibility layer).
func (s *Service) VisibleIDsForOwner(ctx context.Context, ownerID int64) (map[int64]bool, error) {
	if ownerID == 0 {
		return s.visibleLibraryIDs(ctx, &auth.Principal{Kind: "admin", IsAdmin: true})
	}
	member, err := s.Auth.GetMember(ctx, ownerID)
	if err != nil {
		return nil, err
	}
	if member == nil {
		return map[int64]bool{}, nil
	}
	return s.visibleLibraryIDs(ctx, &auth.Principal{Kind: "member", MemberID: member.ID, Member: member})
}

// Get returns one visible library view.
func (s *Service) Get(ctx context.Context, p *auth.Principal, id int64) (*View, error) {
	scope := "visible"
	if p != nil && p.IsAdmin {
		scope = "all"
	}
	views, err := s.List(ctx, p, "", scope)
	if err != nil {
		return nil, err
	}
	for i := range views {
		if views[i].ID == id {
			return &views[i], nil
		}
	}
	return nil, nil
}
