//go:build unit

package service

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExplicitFreeMediaAndSearchTariffsRemainPriced(t *testing.T) {
	zero := 0.0
	group := &Group{
		ID: 84, Platform: PlatformOpenAI, RateMultiplier: 1, ImageRateMultiplier: 1,
		ImagePrice1K: &zero, ImagePrice2K: &zero, ImagePrice4K: &zero,
		VideoPrice480P: &zero, VideoPrice720P: &zero, VideoPrice1080P: &zero,
		AudioRealtimePricePerMin: &zero, AudioTTSPricePerMillionChars: &zero, AudioSTTPricePerHour: &zero,
		SearchPricePer1k: &zero, WebSearchPricePerCall: &zero,
	}
	key := &APIKey{User: &User{ID: 1}, GroupID: &group.ID, Group: group}
	for _, req := range []InflightEstimateRequest{
		{Model: "free-media-tariff", Kind: InflightEstimateImage, Units: 1},
		{Model: "free-media-tariff", Kind: InflightEstimateVideo, Units: 1, VideoDurationSeconds: 1},
		{Model: "free-media-tariff", Kind: InflightEstimateAudio, AudioMode: "realtime", AudioUnits: 1},
		{Model: "free-media-tariff", Kind: InflightEstimateAudio, AudioMode: "tts", AudioUnits: 1},
		{Model: "free-media-tariff", Kind: InflightEstimateAudio, AudioMode: "stt", AudioUnits: 1},
		{Model: "free-media-tariff", Kind: InflightEstimatePerRequest, SearchCalls: 1},
		{Model: "free-media-tariff", Kind: InflightEstimatePerRequest, WebSearchCalls: 1},
	} {
		t.Run(fmt.Sprintf("%d/%s", req.Kind, req.AudioMode), func(t *testing.T) {
			gateway := newInflightEstimateGateway(t, nil)
			cost, priced := gateway.EstimateInflightReservation(context.Background(), key, req)
			require.True(t, priced, "a configured zero media/search tariff is not absent pricing")
			require.Zero(t, cost)
		})
	}
}

func TestKnownSearchSurchargeDoesNotMakeUnknownTextTariffPriced(t *testing.T) {
	gateway := newInflightEstimateGateway(t, nil)
	key := &APIKey{User: &User{ID: 1}, Group: &Group{RateMultiplier: 1, ImageRateMultiplier: 1}}
	_, priced := gateway.EstimateInflightReservation(context.Background(), key, InflightEstimateRequest{
		Model: "unpriced-text-with-search", Kind: InflightEstimateToken, SearchCalls: 1, BodyBytes: 100, MaxTokens: 10,
	})
	require.False(t, priced, "pricing the tool does not price the model's tokens")
}
