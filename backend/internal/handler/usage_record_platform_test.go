package handler

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type billingPlatformChannelRepository struct {
	service.ChannelRepository
}

func (billingPlatformChannelRepository) ListAll(context.Context) ([]service.Channel, error) {
	anthropic, openai := 0.000001, 0.000009
	return []service.Channel{{
		ID: 1, Status: service.StatusActive, GroupIDs: []int64{99},
		ModelPricing: []service.ChannelModelPricing{
			{Platform: service.PlatformAnthropic, Models: []string{"shared-model"}, InputPrice: &anthropic},
			{Platform: service.PlatformOpenAI, Models: []string{"shared-model"}, InputPrice: &openai},
		},
	}}, nil
}

func (billingPlatformChannelRepository) GetGroupPlatforms(context.Context, []int64) (map[int64]string, error) {
	return map[int64]string{99: service.PlatformComposite}, nil
}

func TestUsageRecordTaskPreservesSelectedPlatformPricing(t *testing.T) {
	channels := service.NewChannelService(billingPlatformChannelRepository{}, nil, nil, nil, nil)
	for _, tc := range []struct {
		name   string
		parent context.Context
	}{
		{"composite route", service.WithResolvedTargetPlatform(context.Background(), service.PlatformOpenAI)},
		{"forced platform", context.WithValue(context.Background(), ctxkey.ForcePlatform, service.PlatformOpenAI)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, cancel := context.WithCancel(tc.parent)
			var price float64
			task, abandon := wrapUsageRecordTaskContext(parent, func(ctx context.Context) {
				require.NoError(t, ctx.Err(), "request cancellation must not cancel settlement")
				pricing := channels.GetChannelModelPricing(ctx, 99, "shared-model")
				require.NotNil(t, pricing)
				require.NotNil(t, pricing.InputPrice)
				price = *pricing.InputPrice
			})
			defer abandon()
			cancel()
			pool := newUsageRecordTestPool(t)
			done := make(chan struct{})
			pool.Submit(func(ctx context.Context) {
				task(ctx)
				close(done)
			})
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("usage task did not run")
			}
			require.Equal(t, 0.000009, price, "the asynchronous task must charge the selected platform, not Composite precedence")
		})
	}
}
