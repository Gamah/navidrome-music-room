package main

import (
	"encoding/json"
	"testing"

	"github.com/navidrome/navidrome/plugins/pdk/go/host"
	"github.com/navidrome/navidrome/plugins/pdk/go/scrobbler"
	"github.com/stretchr/testify/mock"
)

func TestPlaybackReportIsForwardedToGateway(t *testing.T) {
	host.ConfigMock.Mock = mock.Mock{}
	host.HTTPMock.Mock = mock.Mock{}
	t.Cleanup(func() { host.ConfigMock.Mock = mock.Mock{}; host.HTTPMock.Mock = mock.Mock{} })
	host.ConfigMock.On("Get", "enabled").Return("", false)
	host.ConfigMock.On("Get", "gateway_internal_url").Return("http://127.0.0.1:4534/", true)
	host.ConfigMock.On("Get", "pairing_token").Return("0123456789abcdef0123456789abcdef", true)
	var sent host.HTTPRequest
	host.HTTPMock.On("Send", mock.Anything).Run(func(args mock.Arguments) { sent = args.Get(0).(host.HTTPRequest) }).
		Return(&host.HTTPResponse{StatusCode: 204}, nil).Once()

	err := (&bridgePlugin{}).PlaybackReport(scrobbler.PlaybackReportRequest{
		Username: "member", State: "playing", PositionMs: 1500, PlayerId: "p1",
		Track: scrobbler.TrackInfo{ID: "track-1", Duration: 180},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sent.URL != "http://127.0.0.1:4534/internal/v1/playback-report" || sent.Headers["Authorization"] != "Bearer 0123456789abcdef0123456789abcdef" {
		t.Fatalf("report sent to the wrong place: %+v", sent)
	}
	var payload playbackReportPayload
	if err := json.Unmarshal(sent.Body, &payload); err != nil || payload.TrackID != "track-1" || payload.State != "playing" || payload.DurationSeconds != 180 {
		t.Fatalf("report payload is wrong: %+v %v", payload, err)
	}
	host.HTTPMock.AssertExpectations(t)
}
