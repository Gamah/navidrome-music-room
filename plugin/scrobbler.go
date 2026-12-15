package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/navidrome/navidrome/plugins/pdk/go/host"
	"github.com/navidrome/navidrome/plugins/pdk/go/scrobbler"
)

// The scrobbler capability exists only to forward playback state: an external
// client playing the room keeps its user's guests alive. Nothing is scrobbled.
// Navidrome calls it only for the users this plugin is permitted, the same
// allowlist the heartbeat sends.

var _ scrobbler.Scrobbler = (*bridgePlugin)(nil)

func init() {
	scrobbler.Register(&bridgePlugin{})
}

func (p *bridgePlugin) IsAuthorized(scrobbler.IsAuthorizedRequest) (bool, error) {
	return configBool("enabled", true), nil
}

func (p *bridgePlugin) NowPlaying(scrobbler.NowPlayingRequest) error { return nil }

func (p *bridgePlugin) Scrobble(scrobbler.ScrobbleRequest) error { return nil }

type playbackReportPayload struct {
	Username        string  `json:"username"`
	TrackID         string  `json:"trackID"`
	State           string  `json:"state"`
	PositionMs      int64   `json:"positionMs"`
	DurationSeconds float64 `json:"durationSeconds"`
	PlayerID        string  `json:"playerID"`
	Timestamp       int64   `json:"timestamp"`
}

func (p *bridgePlugin) PlaybackReport(input scrobbler.PlaybackReportRequest) error {
	if !configBool("enabled", true) {
		return nil
	}
	gatewayURL, ok := configString("gateway_internal_url")
	if !ok {
		return fmt.Errorf("gateway_internal_url is required")
	}
	pairingToken, ok := configString("pairing_token")
	if !ok || len(pairingToken) < 32 {
		return fmt.Errorf("pairing_token must contain at least 32 characters")
	}
	payload, err := json.Marshal(playbackReportPayload{
		Username: input.Username, TrackID: input.Track.ID, State: input.State, PositionMs: input.PositionMs,
		DurationSeconds: float64(input.Track.Duration), PlayerID: input.PlayerId, Timestamp: input.Timestamp,
	})
	if err != nil {
		return fmt.Errorf("encode playback report: %w", err)
	}
	response, err := host.HTTPSend(host.HTTPRequest{
		Method: "POST",
		URL:    strings.TrimRight(gatewayURL, "/") + "/internal/v1/playback-report",
		Headers: map[string]string{
			"Authorization": "Bearer " + pairingToken,
			"Content-Type":  "application/json",
		},
		Body: payload, TimeoutMs: 5000, NoFollowRedirects: true,
	})
	if err != nil {
		return fmt.Errorf("send playback report: %w", err)
	}
	if response == nil || response.StatusCode < 200 || response.StatusCode >= 300 {
		status := int32(0)
		if response != nil {
			status = response.StatusCode
		}
		return fmt.Errorf("gateway rejected playback report with HTTP %d", status)
	}
	return nil
}
