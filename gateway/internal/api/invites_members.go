package api

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/mythezone/navidrome-music-room/gateway/internal/domain"
)

type createInviteRequest struct {
	Kind      string     `json:"kind,omitempty"`
	Label     string     `json:"label"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	MaxUses   int        `json:"maxUses"`
	SingleUse bool       `json:"singleUse"`
}

type redeemInviteRequest struct {
	RoomID string `json:"roomID"`
	Invite string `json:"invite"`
}

type updatePresenceRequest struct {
	ListeningMode   string                    `json:"listeningMode"`
	ListeningStatus string                    `json:"listeningStatus,omitempty"`
	SoloTrack       *domain.NavidromeTrackRef `json:"soloTrack,omitempty"`
}

func (s *Server) listInvites(w http.ResponseWriter, r *http.Request) {
	session, room, member, err := s.requireRoomAccess(r, false)
	if err != nil {
		writeError(w, err)
		return
	}
	manager := requireManager(session, room) == nil
	if !manager && (session.Guest != nil || member == nil) {
		writeError(w, domain.NewError(403, "room_manager_required", "Room owner or Navidrome administrator permission is required"))
		return
	}
	invites, err := s.store.ListInvites(r.Context(), room.RoomID)
	if err != nil {
		writeError(w, err)
		return
	}
	if !manager {
		// Members see only the guest invitations they made.
		own := invites[:0]
		for _, invite := range invites {
			if invite.Kind == domain.InviteGuest && domain.EqualUsername(invite.CreatedBy, session.User.Username) {
				own = append(own, invite)
			}
		}
		invites = own
	}
	writeJSON(w, 200, map[string]any{"invites": invites})
}

func (s *Server) createInvite(w http.ResponseWriter, r *http.Request) {
	session, room, member, err := s.requireRoomAccess(r, false)
	if err != nil {
		writeError(w, err)
		return
	}
	var input createInviteRequest
	if err := decodeJSON(w, r, &input); err != nil {
		writeError(w, err)
		return
	}
	kind := strings.ToLower(strings.TrimSpace(input.Kind))
	if kind == "" {
		kind = domain.InviteMember
	}
	switch kind {
	case domain.InviteMember:
		if err := requireManager(session, room); err != nil {
			writeError(w, err)
			return
		}
	case domain.InviteGuest:
		// Any member may bring guests; the guests are bound to them.
		if session.Guest != nil || member == nil {
			writeError(w, domain.NewError(403, "room_member_required", "Only room members can invite guests"))
			return
		}
		if !room.GuestsEnabled {
			writeError(w, domain.NewError(403, "guests_disabled", "Guests are disabled in this room"))
			return
		}
		if !s.broker.Enabled() {
			writeError(w, domain.NewError(503, "guests_unconfigured", "The gateway has no guest account configured"))
			return
		}
	default:
		writeError(w, domain.NewError(400, "invite_kind_invalid", "Invitation kind must be member or guest"))
		return
	}
	if room.Status != domain.RoomOpen {
		writeError(w, domain.NewError(409, "room_closed", "Room is closed"))
		return
	}
	if err := s.sessions.RequireFreshLease(r.Context()); err != nil {
		writeError(w, err)
		return
	}
	now := time.Now().UTC()
	expires := now.Add(7 * 24 * time.Hour)
	if kind == domain.InviteGuest {
		expires = now.Add(24 * time.Hour)
	}
	if input.ExpiresAt != nil {
		expires = input.ExpiresAt.UTC()
	}
	if !expires.After(now.Add(time.Minute)) || expires.After(now.Add(365*24*time.Hour)) {
		writeError(w, domain.NewError(400, "invite_expiry_invalid", "Invitation expiry must be between one minute and one year"))
		return
	}
	maxUses := input.MaxUses
	if maxUses == 0 {
		maxUses = 20
		if kind == domain.InviteGuest {
			maxUses = 10
		}
	}
	if input.SingleUse {
		maxUses = 1
	}
	if maxUses < 1 || maxUses > 10000 {
		writeError(w, domain.NewError(400, "invite_use_limit_invalid", "Invitation use limit must be between 1 and 10000"))
		return
	}
	inviteID, err := domain.NewID()
	if err != nil {
		writeError(w, err)
		return
	}
	token, err := domain.NewToken()
	if err != nil {
		writeError(w, err)
		return
	}
	invite := domain.Invite{
		InviteID: inviteID, RoomID: room.RoomID, Kind: kind, Label: strings.Join(strings.Fields(input.Label), " "),
		ExpiresAt: expires, MaxUses: maxUses, CreatedBy: session.User.Username, CreatedAt: now, Invite: token,
	}
	if kind == domain.InviteGuest {
		invite.ShareURL = s.guestInviteLink(room.RoomID, token)
	} else {
		invite.ShareURL, invite.DeepLink = s.inviteLinks(room.RoomID, token)
	}
	invite, err = s.store.CreateInvite(r.Context(), invite, domain.TokenHash(token))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, invite)
}

func (s *Server) revokeInvite(w http.ResponseWriter, r *http.Request) {
	session, room, _, err := s.requireRoomAccess(r, false)
	if err != nil {
		writeError(w, err)
		return
	}
	inviteID := r.PathValue("invite_id")
	if domain.ValidateID(inviteID) != nil {
		writeError(w, domain.NewError(400, "invite_id_invalid", "Invitation ID is invalid"))
		return
	}
	invite, err := s.store.GetInvite(r.Context(), room.RoomID, inviteID)
	if err != nil {
		writeError(w, err)
		return
	}
	own := session.Guest == nil && invite.Kind == domain.InviteGuest && domain.EqualUsername(invite.CreatedBy, session.User.Username)
	if !own {
		if err := requireManager(session, room); err != nil {
			writeError(w, err)
			return
		}
	}
	if err := s.store.RevokeInvite(r.Context(), room.RoomID, inviteID, session.User.Username); err != nil {
		writeError(w, err)
		return
	}
	// Revoking a guest invitation ends every guest who came through it.
	s.endGuestsWhere(r.Context(), "invite_revoked", func(guest domain.Guest) bool { return guest.InviteID == inviteID })
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) redeemInvite(w http.ResponseWriter, r *http.Request) {
	session, _, err := s.session(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if session.Guest != nil {
		writeError(w, domain.NewError(403, "guest_forbidden", "Guests cannot redeem member invitations"))
		return
	}
	if err := s.sessions.RequireFreshLease(r.Context()); err != nil {
		writeError(w, err)
		return
	}
	var input redeemInviteRequest
	if err := decodeJSON(w, r, &input); err != nil {
		writeError(w, err)
		return
	}
	if domain.ValidateID(input.RoomID) != nil || len(input.Invite) < 32 || len(input.Invite) > 128 {
		writeError(w, domain.NewError(400, "invite_invalid", "Invitation payload is invalid"))
		return
	}
	room, err := s.store.GetRoom(r.Context(), input.RoomID)
	if err != nil {
		writeError(w, err)
		return
	}
	if room.Status != domain.RoomOpen {
		writeError(w, domain.NewError(409, "room_closed", "Room is closed"))
		return
	}
	if err := requireLibraryAccess(session.User, room); err != nil {
		writeError(w, err)
		return
	}
	member, err := s.store.RedeemInvite(r.Context(), room.RoomID, domain.TokenHash(input.Invite), session.User)
	if err != nil {
		writeError(w, err)
		return
	}
	s.hub.Broadcast(room.RoomID, domain.Event{Type: "room_updated", Payload: room})
	writeJSON(w, 200, map[string]any{"member": member, "room": room})
}

func (s *Server) listMembers(w http.ResponseWriter, r *http.Request) {
	_, room, _, err := s.requireRoomAccess(r, false)
	if err != nil {
		writeError(w, err)
		return
	}
	members, err := s.membersWithPresence(r, room.RoomID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"members": members})
}

func (s *Server) removeMember(w http.ResponseWriter, r *http.Request) {
	session, room, _, err := s.requireRoomAccess(r, false)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := requireManager(session, room); err != nil {
		writeError(w, err)
		return
	}
	username := strings.TrimSpace(r.PathValue("username"))
	if username == "" {
		writeError(w, domain.NewError(400, "username_invalid", "Username is invalid"))
		return
	}
	if err := s.store.RemoveMember(r.Context(), room.RoomID, username, session.User.Username); err != nil {
		writeError(w, err)
		return
	}
	s.hub.KickUser(room.RoomID, username)
	s.endInviterGuests(r.Context(), room.RoomID, username, "inviter_removed")
	members, _ := s.membersWithPresence(r, room.RoomID)
	s.hub.Broadcast(room.RoomID, domain.Event{Type: "presence", Payload: map[string]any{"members": members}})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) joinRoom(w http.ResponseWriter, r *http.Request) {
	session, _, err := s.session(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if session.Guest != nil {
		writeError(w, domain.NewError(403, "guest_forbidden", "Guests join through their invitation"))
		return
	}
	roomID := r.PathValue("room_id")
	room, err := s.store.GetRoom(r.Context(), roomID)
	if err != nil {
		writeError(w, err)
		return
	}
	if room.Status != domain.RoomOpen {
		writeError(w, domain.NewError(409, "room_closed", "Room is closed"))
		return
	}
	if err := requireLibraryAccess(session.User, room); err != nil {
		writeError(w, err)
		return
	}
	member, err := s.store.TouchMember(r.Context(), roomID, session.User)
	if err != nil && session.User.Admin {
		member, err = s.store.UpsertMember(r.Context(), roomID, session.User, "member", session.User.Username, "member.admin_joined")
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"member": member, "room": room})
}

func (s *Server) leaveRoom(w http.ResponseWriter, r *http.Request) {
	session, room, _, err := s.requireRoomAccess(r, true)
	if err != nil {
		writeError(w, err)
		return
	}
	if session.Guest != nil {
		s.endGuest(r.Context(), session.Guest.GuestID, "left")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := s.store.LeaveRoom(r.Context(), room.RoomID, session.User.Username); err != nil {
		writeError(w, err)
		return
	}
	s.hub.KickUser(room.RoomID, session.User.Username)
	s.endInviterGuests(r.Context(), room.RoomID, session.User.Username, "inviter_left")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) updatePresence(w http.ResponseWriter, r *http.Request) {
	session, room, member, err := s.requireRoomAccess(r, true)
	if err != nil {
		writeError(w, err)
		return
	}
	var input updatePresenceRequest
	if err := decodeJSON(w, r, &input); err != nil {
		writeError(w, err)
		return
	}
	mode := strings.ToLower(strings.TrimSpace(input.ListeningMode))
	if mode != "together" && mode != "solo" {
		writeError(w, domain.NewError(400, "presence_invalid", "Listening mode must be together or solo"))
		return
	}
	state := s.hub.SetListeningState(room.RoomID, session.User.Username, domain.MemberListeningState{
		Mode:      mode,
		Status:    input.ListeningStatus,
		SoloTrack: input.SoloTrack,
	})
	updated := *member
	updated.ListeningMode = state.Mode
	updated.ListeningStatus = state.Status
	updated.SoloTrack = state.SoloTrack
	for username := range s.hub.OnlineUsers(room.RoomID) {
		if domain.EqualUsername(username, updated.Username) {
			updated.Online = true
			break
		}
	}
	writeJSON(w, 200, updated)
}

func (s *Server) membersWithPresence(r *http.Request, roomID string) ([]domain.Member, error) {
	return s.roomMembers(r.Context(), roomID)
}

// roomMembers lists members with presence, followed by live guests.
func (s *Server) roomMembers(ctx context.Context, roomID string) ([]domain.Member, error) {
	members, err := s.store.ListMembers(ctx, roomID)
	if err != nil {
		return nil, err
	}
	online := s.hub.OnlineUsers(roomID)
	listening := s.hub.ListeningStates(roomID)
	for index := range members {
		for username := range online {
			if domain.EqualUsername(username, members[index].Username) {
				members[index].Online = true
				break
			}
		}
		if state, ok := listening[strings.ToLower(members[index].Username)]; ok {
			members[index].ListeningMode = state.Mode
			members[index].ListeningStatus = state.Status
			members[index].SoloTrack = state.SoloTrack
		} else if members[index].Online {
			members[index].ListeningMode = "together"
		}
	}
	return append(members, s.guestMembers(roomID)...), nil
}

func (s *Server) guestInviteLink(roomID, token string) string {
	share := *s.config.GatewayPublic
	share.Path = strings.TrimRight(share.Path, "/") + "/join/" + roomID
	share.RawQuery = ""
	share.Fragment = "guest=" + token
	return share.String()
}

func (s *Server) inviteLinks(roomID, token string) (string, string) {
	share := *s.config.GatewayPublic
	share.Path = strings.TrimRight(share.Path, "/") + "/join/" + roomID
	share.RawQuery = ""
	share.Fragment = "invite=" + token
	deepQuery := url.Values{}
	deepQuery.Set("server", s.config.NavidromePublic.String())
	deepQuery.Set("gateway", s.config.GatewayPublic.String())
	deepQuery.Set("room", roomID)
	deepQuery.Set("invite", token)
	deep := url.URL{Scheme: "musicmate", Host: "join", RawQuery: deepQuery.Encode()}
	return share.String(), deep.String()
}
