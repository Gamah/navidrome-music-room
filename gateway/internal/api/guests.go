package api

import (
	"context"
	"crypto/rand"
	"errors"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/mythezone/navidrome-music-room/gateway/internal/auth"
	"github.com/mythezone/navidrome-music-room/gateway/internal/domain"
)

const (
	guestShareLifetime = 24 * time.Hour
	guestShareRenewal  = 12 * time.Hour
	guestPlaylistLimit = 200
	// A playing report with no follow-up stays valid this long past the
	// track's expected end, in case Navidrome's "expired" report is lost.
	externalReportGrace = 2 * time.Minute
)

type guestEntry struct {
	guest        domain.Guest
	shareExpires time.Time
}

type roomGuestState struct {
	playlistID string
	tracks     []string
	synced     bool
	lastLive   map[string]time.Time // inviter (lower case) -> last time live
}

type receivedReport struct {
	report   domain.PlaybackReport
	received time.Time
}

// guestRegistry holds every live guest. Nothing about guests is persisted: a
// gateway restart ends them all.
type guestRegistry struct {
	mu      sync.Mutex
	guests  map[string]*guestEntry
	rooms   map[string]*roomGuestState
	reports map[string]receivedReport
	dirty   map[string]bool
	poke    chan struct{}
}

func newGuestRegistry() *guestRegistry {
	return &guestRegistry{
		guests: map[string]*guestEntry{}, rooms: map[string]*roomGuestState{},
		reports: map[string]receivedReport{}, dirty: map[string]bool{}, poke: make(chan struct{}, 1),
	}
}

func (g *guestRegistry) get(guestID string) (domain.Guest, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	entry, ok := g.guests[guestID]
	if !ok {
		return domain.Guest{}, false
	}
	return entry.guest, true
}

func (g *guestRegistry) inRoom(roomID string) []domain.Guest {
	g.mu.Lock()
	defer g.mu.Unlock()
	result := make([]domain.Guest, 0)
	for _, entry := range g.guests {
		if entry.guest.RoomID == roomID {
			result = append(result, entry.guest)
		}
	}
	slices.SortFunc(result, func(a, b domain.Guest) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return result
}

func (g *guestRegistry) isGuest(username string) bool {
	if !strings.HasPrefix(username, domain.GuestUsernamePrefix) {
		return false
	}
	_, ok := g.get(strings.TrimPrefix(username, domain.GuestUsernamePrefix))
	return ok
}

func (g *guestRegistry) markDirty(roomID string) {
	g.mu.Lock()
	if _, ok := g.rooms[roomID]; ok {
		g.dirty[roomID] = true
	}
	g.mu.Unlock()
	select {
	case g.poke <- struct{}{}:
	default:
	}
}

// withoutGuests drops guest usernames from a hub online set, for the member
// accounting that should not count guests.
func (s *Server) withoutGuests(online map[string]bool) map[string]bool {
	for username := range online {
		if s.guests.isGuest(username) {
			delete(online, username)
		}
	}
	return online
}

func (s *Server) guestMembers(roomID string) []domain.Member {
	online := s.hub.OnlineUsers(roomID)
	result := make([]domain.Member, 0)
	for _, guest := range s.guests.inRoom(roomID) {
		result = append(result, guestMember(guest, online[guest.Username]))
	}
	return result
}

func guestMember(guest domain.Guest, online bool) domain.Member {
	member := domain.Member{
		RoomID: guest.RoomID, Username: guest.Username, DisplayName: guest.DisplayName, Role: domain.RoleGuest,
		Active: true, Online: online, GuestID: guest.GuestID, InvitedBy: guest.InvitedBy, InvitedByName: guest.InvitedByName,
		JoinedAt: guest.CreatedAt, LastSeenAt: guest.CreatedAt,
	}
	if online {
		member.ListeningMode = "together"
	}
	return member
}

// guestRoomMember resolves a guest session to its synthetic room member.
func (s *Server) guestRoomMember(session domain.Session, roomID string) (domain.Member, error) {
	if session.Guest == nil || session.Guest.RoomID != roomID {
		return domain.Member{}, domain.NewError(403, "room_member_required", "Room membership is required")
	}
	guest, ok := s.guests.get(session.Guest.GuestID)
	if !ok {
		return domain.Member{}, domain.NewError(403, "guest_ended", "This guest session has ended")
	}
	return guestMember(guest, false), nil
}

type redeemGuestRequest struct {
	RoomID      string `json:"roomID"`
	Invite      string `json:"invite"`
	DisplayName string `json:"displayName"`
}

func (s *Server) redeemGuest(w http.ResponseWriter, r *http.Request) {
	if !s.broker.Enabled() {
		writeError(w, domain.NewError(503, "guests_unconfigured", "The gateway has no guest account configured"))
		return
	}
	if err := s.sessions.RequireFreshLease(r.Context()); err != nil {
		writeError(w, err)
		return
	}
	var input redeemGuestRequest
	if err := decodeJSON(w, r, &input); err != nil {
		writeError(w, err)
		return
	}
	if domain.ValidateID(input.RoomID) != nil || len(input.Invite) < 32 || len(input.Invite) > 128 {
		writeError(w, domain.NewError(400, "invite_invalid", "Invitation payload is invalid"))
		return
	}
	name, err := normalizeGuestName(input.DisplayName)
	if err != nil {
		writeError(w, err)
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
	if !room.GuestsEnabled {
		writeError(w, domain.NewError(403, "guests_disabled", "Guests are disabled in this room"))
		return
	}
	if name != "" {
		if err := s.guestNameAvailable(r.Context(), room.RoomID, name); err != nil {
			writeError(w, err)
			return
		}
	}
	invite, err := s.store.RedeemGuestInvite(r.Context(), room.RoomID, domain.TokenHash(input.Invite))
	if err != nil {
		writeError(w, err)
		return
	}
	inviter, err := s.eligibleInviter(r.Context(), room.RoomID, invite.CreatedBy)
	if err != nil {
		writeError(w, err)
		return
	}
	guestFolders, err := s.broker.Folders(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	folders := make([]int, 0)
	for _, folder := range room.MusicFolderIDs {
		if domain.ContainsFolder(guestFolders, folder) {
			folders = append(folders, folder)
		}
	}
	if len(folders) == 0 {
		writeError(w, domain.NewError(503, "guest_library_unavailable", "The guest account cannot access this room's music folders"))
		return
	}
	if name == "" {
		if name, err = s.generatedGuestName(r.Context(), room.RoomID); err != nil {
			writeError(w, err)
			return
		}
	}
	guestID, err := domain.NewID()
	if err != nil {
		writeError(w, err)
		return
	}
	playlistID, err := s.syncGuestPlaylist(r.Context(), room.RoomID, true)
	if err != nil {
		writeError(w, err)
		return
	}
	expires := time.Now().UTC().Add(guestShareLifetime)
	shareID, err := s.broker.CreateShare(r.Context(), playlistID, auth.GuestShareDescription+guestID, expires)
	if err != nil {
		writeError(w, err)
		return
	}
	guest := domain.Guest{
		GuestID: guestID, RoomID: room.RoomID, InviteID: invite.InviteID, Username: domain.GuestUsernamePrefix + guestID,
		DisplayName: name, InvitedBy: inviter.Username, InvitedByName: inviter.DisplayName, ShareID: shareID,
		CreatedAt: time.Now().UTC(),
	}
	s.guests.mu.Lock()
	s.guests.guests[guestID] = &guestEntry{guest: guest, shareExpires: expires}
	state := s.guests.rooms[room.RoomID]
	if state == nil {
		state = &roomGuestState{playlistID: playlistID, lastLive: map[string]time.Time{}}
		s.guests.rooms[room.RoomID] = state
		s.guests.dirty[room.RoomID] = true
	}
	if _, ok := state.lastLive[strings.ToLower(inviter.Username)]; !ok {
		// A new guest gets a full idle period before their inviter must play.
		state.lastLive[strings.ToLower(inviter.Username)] = time.Now()
	}
	s.guests.mu.Unlock()
	token, session, err := s.sessions.AddGuest(guest, folders)
	if err != nil {
		s.endGuest(context.WithoutCancel(r.Context()), guestID, "")
		writeError(w, err)
		return
	}
	_ = s.store.Audit(r.Context(), inviter.Username, room.RoomID, "guest.joined", map[string]string{"guestID": guestID, "inviteID": invite.InviteID, "displayName": name})
	s.broadcastPresence(r, room.RoomID)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"sessionToken": token, "expiresAt": session.ExpiresAt, "user": session.User, "guest": guest, "room": room,
		"navidromeBaseURL": s.sessions.NavidromePublic(), "gatewayBaseURL": s.sessions.GatewayPublic(),
	})
}

// eligibleInviter returns the inviter's membership while they may still have
// guests: authorized by the plugin and an active room member.
func (s *Server) eligibleInviter(ctx context.Context, roomID, username string) (domain.Member, error) {
	allowed, err := s.sessions.Allowlisted(ctx, username)
	if err != nil {
		return domain.Member{}, err
	}
	if !allowed {
		return domain.Member{}, domain.NewError(403, "guest_inviter_unavailable", "The member who invited this guest can no longer have guests")
	}
	member, err := s.store.ActiveMember(ctx, roomID, username)
	if err != nil {
		return domain.Member{}, domain.NewError(403, "guest_inviter_unavailable", "The member who invited this guest can no longer have guests")
	}
	return member, nil
}

func normalizeGuestName(raw string) (string, error) {
	name := strings.Join(strings.Fields(raw), " ")
	if len([]rune(name)) > 32 {
		return "", domain.NewError(400, "guest_name_invalid", "Guest name must contain at most 32 characters")
	}
	for _, char := range name {
		if unicode.IsControl(char) {
			return "", domain.NewError(400, "guest_name_invalid", "Guest name contains invalid characters")
		}
	}
	return name, nil
}

func (s *Server) guestNameAvailable(ctx context.Context, roomID, name string) error {
	members, err := s.store.ListMembers(ctx, roomID)
	if err != nil {
		return err
	}
	for _, member := range members {
		if strings.EqualFold(member.DisplayName, name) || strings.EqualFold(member.Username, name) {
			return domain.NewError(409, "guest_name_taken", "A member already uses this name")
		}
	}
	for _, guest := range s.guests.inRoom(roomID) {
		if strings.EqualFold(guest.DisplayName, name) {
			return domain.NewError(409, "guest_name_taken", "A guest already uses this name")
		}
	}
	return nil
}

var (
	guestAdjectives = []string{"amber", "brisk", "calm", "dusky", "eager", "fuzzy", "gentle", "hazy", "jolly", "keen", "lucky", "mellow", "nimble", "quiet", "rosy", "sunny", "tidy", "velvet", "witty", "zesty"}
	guestNouns      = []string{"otter", "falcon", "maple", "comet", "badger", "heron", "lynx", "pebble", "fox", "willow", "panda", "raven", "koala", "cedar", "dolphin", "finch", "moose", "tiger", "walrus", "yak"}
)

func randomIndex(n int) int {
	value, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0
	}
	return int(value.Int64())
}

func (s *Server) generatedGuestName(ctx context.Context, roomID string) (string, error) {
	for range 20 {
		name := guestAdjectives[randomIndex(len(guestAdjectives))] + "-" + guestNouns[randomIndex(len(guestNouns))] + "-" + big.NewInt(int64(10+randomIndex(90))).String()
		if s.guestNameAvailable(ctx, roomID, name) == nil {
			return name, nil
		}
	}
	return "", domain.NewError(409, "guest_name_taken", "Could not pick a free guest name")
}

// endGuest removes a guest everywhere: registry, session, socket, and their
// Navidrome share, so the next stream request fails. Reason is the audit
// action suffix; empty skips the audit record.
func (s *Server) endGuest(ctx context.Context, guestID, reason string) {
	s.guests.mu.Lock()
	entry, ok := s.guests.guests[guestID]
	if ok {
		delete(s.guests.guests, guestID)
	}
	s.guests.mu.Unlock()
	if !ok {
		return
	}
	guest := entry.guest
	s.sessions.RevokeGuest(guestID)
	s.hub.KickUser(guest.RoomID, guest.Username)
	if err := s.broker.DeleteShare(ctx, guest.ShareID); err != nil {
		s.logger.Warn("guest share delete failed", "room_id", guest.RoomID, "guest_id", guestID, "error", err)
	}
	if reason != "" {
		_ = s.store.Audit(ctx, guest.InvitedBy, guest.RoomID, "guest.ended", map[string]string{"guestID": guestID, "reason": reason})
	}
	if members, err := s.roomMembers(ctx, guest.RoomID); err == nil {
		s.hub.Broadcast(guest.RoomID, domain.Event{Type: "presence", Payload: map[string]any{"members": members}})
	}
}

// endGuestsWhere ends every guest the predicate selects.
func (s *Server) endGuestsWhere(ctx context.Context, reason string, selected func(domain.Guest) bool) int {
	s.guests.mu.Lock()
	var ids []string
	for id, entry := range s.guests.guests {
		if selected(entry.guest) {
			ids = append(ids, id)
		}
	}
	s.guests.mu.Unlock()
	for _, id := range ids {
		s.endGuest(ctx, id, reason)
	}
	return len(ids)
}

func (s *Server) endInviterGuests(ctx context.Context, roomID, inviter, reason string) {
	s.endGuestsWhere(ctx, reason, func(guest domain.Guest) bool {
		return guest.RoomID == roomID && domain.EqualUsername(guest.InvitedBy, inviter)
	})
}

func (s *Server) removeGuest(w http.ResponseWriter, r *http.Request) {
	session, room, _, err := s.requireRoomAccess(r, true)
	if err != nil {
		writeError(w, err)
		return
	}
	guest, ok := s.guests.get(r.PathValue("guest_id"))
	if !ok || guest.RoomID != room.RoomID {
		writeError(w, domain.NewError(404, "guest_not_found", "Guest was not found"))
		return
	}
	self := session.Guest != nil && session.Guest.GuestID == guest.GuestID
	if !self && !domain.EqualUsername(session.User.Username, guest.InvitedBy) && requireManager(session, room) != nil {
		writeError(w, domain.NewError(403, "guest_remove_forbidden", "Only the inviter, the room owner or an administrator can remove this guest"))
		return
	}
	reason := "removed"
	if self {
		reason = "left"
	}
	s.endGuest(r.Context(), guest.GuestID, reason)
	w.WriteHeader(http.StatusNoContent)
}

// endAllGuests is the room's kill switch: every guest ends and every guest
// invitation is revoked, so the links cannot be reused.
func (s *Server) endAllGuests(w http.ResponseWriter, r *http.Request) {
	session, room, _, err := s.requireRoomAccess(r, false)
	if err != nil {
		writeError(w, err)
		return
	}
	if session.Guest != nil || requireManager(session, room) != nil {
		writeError(w, domain.NewError(403, "room_manager_required", "Room owner or Navidrome administrator permission is required"))
		return
	}
	invites, err := s.store.ListInvites(r.Context(), room.RoomID)
	if err != nil {
		writeError(w, err)
		return
	}
	revoked := 0
	for _, invite := range invites {
		if invite.Kind == domain.InviteGuest && invite.RevokedAt == nil {
			if err := s.store.RevokeInvite(r.Context(), room.RoomID, invite.InviteID, session.User.Username); err == nil {
				revoked++
			}
		}
	}
	ended := s.endGuestsWhere(r.Context(), "killed", func(guest domain.Guest) bool { return guest.RoomID == room.RoomID })
	_ = s.store.Audit(r.Context(), session.User.Username, room.RoomID, "guest.killed", map[string]int{"guests": ended, "invites": revoked})
	writeJSON(w, http.StatusOK, map[string]int{"endedGuests": ended, "revokedInvites": revoked})
}

// guestMedia gives a guest the stream URL of every track their share holds:
// the previous track, the current one and the pending queue.
func (s *Server) guestMedia(w http.ResponseWriter, r *http.Request) {
	session, room, _, err := s.requireRoomAccess(r, true)
	if err != nil {
		writeError(w, err)
		return
	}
	if session.Guest == nil {
		writeError(w, domain.NewError(403, "guest_session_required", "Only guests use share streams"))
		return
	}
	guest, ok := s.guests.get(session.Guest.GuestID)
	if !ok {
		writeError(w, domain.NewError(403, "guest_ended", "This guest session has ended"))
		return
	}
	tokens, err := s.broker.ShareStreams(r.Context(), guest.ShareID)
	if err != nil {
		writeError(w, err)
		return
	}
	base := strings.TrimRight(s.sessions.NavidromePublic(), "/") + "/share/s/"
	tracks := make(map[string]string, len(tokens))
	for id, token := range tokens {
		tracks[id] = base + token
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"roomID": room.RoomID, "tracks": tracks})
}

// guestMetadata answers a guest's read-only OpenSubsonic call as the guest
// account, in the OpenSubsonic envelope.
func (s *Server) guestMetadata(w http.ResponseWriter, r *http.Request) {
	session, _, _, err := s.requireRoomAccess(r, true)
	if err != nil {
		writeError(w, err)
		return
	}
	if session.Guest == nil {
		writeError(w, domain.NewError(403, "guest_session_required", "Members query Navidrome directly"))
		return
	}
	body, err := s.broker.Metadata(r.Context(), r.PathValue("method"), r.URL.Query(), session.User.MusicFolderIDs)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(`{"subsonic-response":`))
	_, _ = w.Write(body)
	_, _ = w.Write([]byte("}"))
}

// pluginPlaybackReport receives an external client's playback state for an
// authorized member, forwarded by the plugin's scrobbler capability.
func (s *Server) pluginPlaybackReport(w http.ResponseWriter, r *http.Request) {
	if !s.pluginAuthorized(r) {
		writeError(w, domain.NewError(401, "plugin_unauthorized", "Plugin pairing token is invalid"))
		return
	}
	var report domain.PlaybackReport
	if err := decodeJSON(w, r, &report); err != nil {
		writeError(w, err)
		return
	}
	username := strings.ToLower(strings.TrimSpace(report.Username))
	if username == "" || report.TrackID == "" {
		writeError(w, domain.NewError(400, "playback_report_invalid", "Username and track are required"))
		return
	}
	s.guests.mu.Lock()
	s.guests.reports[username] = receivedReport{report: report, received: time.Now()}
	s.guests.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// roomTrackIDs returns the tracks the room's guest playlist holds: one
// previous track, the current track, and the pending queue in play order.
func (s *Server) roomTrackIDs(ctx context.Context, roomID string) ([]string, domain.PlaybackState, error) {
	playback, err := s.store.Playback(ctx, roomID)
	if err != nil {
		return nil, domain.PlaybackState{}, err
	}
	history, err := s.store.History(ctx, roomID, 3, 0)
	if err != nil {
		return nil, playback, err
	}
	queue, err := s.store.ListQueue(ctx, roomID)
	if err != nil {
		return nil, playback, err
	}
	seen := map[string]bool{}
	ids := make([]string, 0, len(queue)+3)
	add := func(id string) {
		if id != "" && !seen[id] && len(ids) < guestPlaylistLimit {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, entry := range history {
		if playback.CurrentTrack == nil || entry.Track.ID != playback.CurrentTrack.ID {
			add(entry.Track.ID)
			break
		}
	}
	if playback.CurrentTrack != nil {
		add(playback.CurrentTrack.ID)
	}
	if playback.NextTrack != nil {
		add(playback.NextTrack.ID)
	}
	for _, entry := range queue {
		add(entry.Track.ID)
	}
	return ids, playback, nil
}

// syncGuestPlaylist brings the room's guest playlist in step with the room
// and returns its ID. It tells guests to refetch their stream URLs when the
// tracks change.
func (s *Server) syncGuestPlaylist(ctx context.Context, roomID string, create bool) (string, error) {
	s.guests.mu.Lock()
	state := s.guests.rooms[roomID]
	if state == nil && create {
		state = &roomGuestState{lastLive: map[string]time.Time{}}
		s.guests.rooms[roomID] = state
	}
	if state == nil {
		s.guests.mu.Unlock()
		return "", nil
	}
	playlistID, previous, synced := state.playlistID, slices.Clone(state.tracks), state.synced
	delete(s.guests.dirty, roomID)
	s.guests.mu.Unlock()

	if playlistID == "" {
		id, err := s.broker.EnsurePlaylist(ctx, "Music Room guests "+roomID)
		if err != nil {
			return "", err
		}
		playlistID = id
	}
	ids, _, err := s.roomTrackIDs(ctx, roomID)
	if err != nil {
		return "", err
	}
	changed := !synced || !slices.Equal(ids, previous)
	if changed {
		if err := s.broker.SetPlaylist(ctx, playlistID, ids); err != nil {
			return "", err
		}
	}
	s.guests.mu.Lock()
	if current := s.guests.rooms[roomID]; current != nil {
		current.playlistID, current.tracks, current.synced = playlistID, ids, true
	}
	s.guests.mu.Unlock()
	if changed {
		s.notifyGuestMedia(roomID, "")
	}
	return playlistID, nil
}

// notifyGuestMedia tells a room's guests, or one guest, to refetch stream URLs.
func (s *Server) notifyGuestMedia(roomID, guestUsername string) {
	s.hub.BroadcastUsers(func(username string) bool {
		if guestUsername != "" {
			return username == guestUsername
		}
		if !strings.HasPrefix(username, domain.GuestUsernamePrefix) {
			return false
		}
		guest, ok := s.guests.get(strings.TrimPrefix(username, domain.GuestUsernamePrefix))
		return ok && guest.RoomID == roomID
	}, domain.Event{Type: "guest_media", Payload: map[string]string{"roomID": roomID}})
}

// RunGuests keeps guest playlists in step with their rooms, renews shares and
// ends guests whose inviter has gone idle or lost access.
func (s *Server) RunGuests(ctx context.Context) {
	if !s.broker.Enabled() {
		return
	}
	s.cleanupGuestShares(ctx)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.guests.poke:
			s.syncDirtyGuestRooms(ctx)
		case <-ticker.C:
			s.syncDirtyGuestRooms(ctx)
			s.sweepGuests(ctx)
		}
	}
}

// cleanupGuestShares deletes shares left by an earlier gateway process: no
// guest survives a restart, so none of them is live.
func (s *Server) cleanupGuestShares(ctx context.Context) {
	shares, err := s.broker.GatewayShares(ctx)
	if err != nil {
		s.logger.Warn("guest share cleanup failed", "error", err)
		return
	}
	for _, id := range shares {
		if err := s.broker.DeleteShare(ctx, id); err != nil {
			s.logger.Warn("guest share delete failed", "share_id", id, "error", err)
		}
	}
	if len(shares) > 0 {
		s.logger.Info("deleted guest shares from an earlier run", "count", len(shares))
	}
}

func (s *Server) syncDirtyGuestRooms(ctx context.Context) {
	s.guests.mu.Lock()
	rooms := make([]string, 0, len(s.guests.dirty))
	for roomID := range s.guests.dirty {
		rooms = append(rooms, roomID)
	}
	s.guests.mu.Unlock()
	for _, roomID := range rooms {
		if _, err := s.syncGuestPlaylist(ctx, roomID, false); err != nil {
			s.logger.Warn("guest playlist sync failed", "room_id", roomID, "error", err)
		}
	}
}

func (s *Server) sweepGuests(ctx context.Context) {
	s.guests.mu.Lock()
	byRoom := map[string]map[string]bool{}
	var renew []*guestEntry
	now := time.Now()
	for _, entry := range s.guests.guests {
		if byRoom[entry.guest.RoomID] == nil {
			byRoom[entry.guest.RoomID] = map[string]bool{}
		}
		byRoom[entry.guest.RoomID][entry.guest.InvitedBy] = true
		if entry.shareExpires.Sub(now) < guestShareRenewal {
			copied := *entry
			renew = append(renew, &copied)
		}
	}
	for roomID := range s.guests.rooms {
		if byRoom[roomID] == nil {
			delete(s.guests.rooms, roomID)
			delete(s.guests.dirty, roomID)
		}
	}
	s.guests.mu.Unlock()

	for _, entry := range renew {
		expires := time.Now().UTC().Add(guestShareLifetime)
		if err := s.broker.ExtendShare(ctx, entry.guest.ShareID, expires); err != nil {
			s.logger.Warn("guest share renewal failed", "guest_id", entry.guest.GuestID, "error", err)
			continue
		}
		s.guests.mu.Lock()
		if current := s.guests.guests[entry.guest.GuestID]; current != nil {
			current.shareExpires = expires
		}
		s.guests.mu.Unlock()
		s.notifyGuestMedia(entry.guest.RoomID, entry.guest.Username)
	}

	for roomID, inviters := range byRoom {
		room, err := s.store.GetRoom(ctx, roomID)
		if err != nil || room.Status != domain.RoomOpen || !room.GuestsEnabled {
			s.endGuestsWhere(ctx, "room_unavailable", func(guest domain.Guest) bool { return guest.RoomID == roomID })
			continue
		}
		ids, playback, err := s.roomTrackIDs(ctx, roomID)
		if err != nil {
			s.logger.Warn("guest liveness check failed", "room_id", roomID, "error", err)
			continue
		}
		listening := s.hub.ListeningStates(roomID)
		online := s.hub.OnlineUsers(roomID)
		for inviter := range inviters {
			if _, err := s.eligibleInviter(ctx, roomID, inviter); err != nil {
				var roomError *domain.Error
				if errors.As(err, &roomError) && roomError.Code == "guest_inviter_unavailable" {
					s.endInviterGuests(ctx, roomID, inviter, "inviter_unavailable")
				}
				continue
			}
			key := strings.ToLower(inviter)
			live := s.inviterLive(inviter, playback, ids, online, listening)
			s.guests.mu.Lock()
			state := s.guests.rooms[roomID]
			idle := false
			if state != nil {
				if live {
					state.lastLive[key] = now
				} else if last, ok := state.lastLive[key]; !ok || now.Sub(last) > time.Duration(room.GuestIdleMinutes)*time.Minute {
					idle = true
					delete(state.lastLive, key)
				}
			}
			s.guests.mu.Unlock()
			if idle {
				s.endInviterGuests(ctx, roomID, inviter, "inviter_idle")
			}
		}
	}
}

// inviterLive reports whether the inviter is playing the room: their room
// client is connected in Together mode while the room plays, or an external
// client reports playing a track the room holds. A paused room is idle for
// everyone.
func (s *Server) inviterLive(inviter string, playback domain.PlaybackState, roomTracks []string, online map[string]bool, listening map[string]domain.MemberListeningState) bool {
	if playback.Status != domain.PlaybackPlaying {
		return false
	}
	for username := range online {
		if !domain.EqualUsername(username, inviter) {
			continue
		}
		state, ok := listening[strings.ToLower(inviter)]
		if !ok || (state.Mode == "together" && state.Status != domain.PlaybackPaused) {
			return true
		}
	}
	s.guests.mu.Lock()
	received, ok := s.guests.reports[strings.ToLower(inviter)]
	s.guests.mu.Unlock()
	if !ok || (received.report.State != "playing" && received.report.State != "starting") {
		return false
	}
	remaining := 15 * time.Minute
	if received.report.DurationSeconds > 0 {
		remaining = time.Duration(received.report.DurationSeconds*float64(time.Second)) - time.Duration(received.report.PositionMs)*time.Millisecond
	}
	if time.Since(received.received) > remaining+externalReportGrace {
		return false
	}
	return slices.Contains(roomTracks, received.report.TrackID)
}

func (s *Server) broadcastPresence(r *http.Request, roomID string) {
	members, err := s.membersWithPresence(r, roomID)
	if err != nil {
		return
	}
	s.hub.Broadcast(roomID, domain.Event{Type: "presence", Payload: map[string]any{"members": members}})
}
