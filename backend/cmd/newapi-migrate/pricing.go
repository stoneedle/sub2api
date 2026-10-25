package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/migration/newapi"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type textPricingInput struct {
	Model               string                    `json:"model"`
	Expression          string                    `json:"expression"`
	Ratio               *newapi.RatioTokenFactors `json:"ratio,omitempty"`
	Platform            string                    `json:"platform"`
	TargetCreditsPerCNY float64                   `json:"target_credits_per_cny"`
}

func convertPricingFile(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var inputs []textPricingInput
	if err := decoder.Decode(&inputs); err != nil {
		return nil, errors.New("invalid text pricing input; expected model, expression or complete effective ratio factors, concrete platform and explicit target_credits_per_cny")
	}
	if decoder.Decode(new(any)) != io.EOF || len(inputs) == 0 {
		return nil, errors.New("pricing input must be one non-empty JSON array")
	}
	out := make([]service.ChannelModelPricing, 0, len(inputs))
	for _, input := range inputs {
		if (input.Expression != "") == (input.Ratio != nil) {
			return nil, errors.New("each text price requires exactly one expression or effective ratio contract")
		}
		var pricing service.ChannelModelPricing
		var err error
		if input.Ratio != nil {
			pricing, err = newapi.ConvertRatioTextTokenPricing(input.Model, input.Platform, input.TargetCreditsPerCNY, *input.Ratio)
		} else {
			pricing, err = newapi.ConvertTextTokenPricing(input.Model, input.Expression, input.Platform, input.TargetCreditsPerCNY)
		}
		if err != nil {
			return nil, fmt.Errorf("text pricing for model %q: %w", input.Model, err)
		}
		out = append(out, pricing)
	}
	return map[string]any{
		"stage":                  "offline text/cache pricing conversion; no target state changed",
		"native_owner":           "Channel pricing (channel_model_pricing + channel_pricing_intervals); NOT groups.model_pricing",
		"required_group_setting": "long_context_pricing_enabled=true; no higher-priority group model pricing overrides",
		"scope":                  "text/cache tokens only; source and target share the explicitly supplied credit conversion factor; media, request/time rules and final ledger rounding require their own mappings",
		"converted_models":       len(out), "pricing": out,
	}, nil
}

func importDevelopmentTextPrices(path string) (map[string]any, error) {
	converted, err := convertPricingFile(path)
	if err != nil {
		return nil, err
	}
	pricing := converted["pricing"].([]service.ChannelModelPricing)
	expected, err := canonicalPricing(pricing)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	db, err := openDevelopmentTarget(ctx)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	repo := repository.NewChannelRepository(db)
	const name = "New API converted text pricing"
	channels, err := repo.ListAll(ctx)
	if err != nil {
		return nil, err
	}
	var target *service.Channel
	for i := range channels {
		if channels[i].Name == name {
			target = &channels[i]
			break
		}
	}
	created := target == nil
	if created {
		target = &service.Channel{
			Name: name, Description: "Offline migration preparation; review currency policy and group bindings before activation",
			Status: service.StatusDisabled, BillingModelSource: service.BillingModelSourceRequested,
			Features: "[]", ModelPricing: pricing,
		}
		// Native repository owns one transaction for Channel + all price cards
		// and intervals. Do not add a parallel persistence path or schema here.
		if err := repo.Create(ctx, target); err != nil {
			return nil, err
		}
	}
	stored, err := repo.GetByID(ctx, target.ID)
	if err != nil {
		return nil, err
	}
	actual, err := canonicalPricing(stored.ModelPricing)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(expected, actual) {
		return nil, errors.New("native persisted prices differ from this conversion; no automatic overwrite is permitted")
	}
	sum := sha256.Sum256(actual)
	return map[string]any{
		"database": "sub2api_dev", "native_channel_id": stored.ID,
		"created": created, "converted_models": len(pricing),
		"verified_persisted_pricing_sha256": hex.EncodeToString(sum[:]),
		"traffic_activation_performed":      false,
		"note":                              "price cards are preparation data; currency, group bindings and overall migration remain separate review surfaces",
	}, nil
}

func canonicalPricing(entries []service.ChannelModelPricing) ([]byte, error) {
	out := make([]service.ChannelModelPricing, 0, len(entries))
	for _, entry := range entries {
		entry.ID, entry.ChannelID = 0, 0
		entry.CreatedAt, entry.UpdatedAt = time.Time{}, time.Time{}
		entry.Intervals = append([]service.PricingInterval(nil), entry.Intervals...)
		for i := range entry.Intervals {
			entry.Intervals[i].ID, entry.Intervals[i].PricingID = 0, 0
			entry.Intervals[i].CreatedAt, entry.Intervals[i].UpdatedAt = time.Time{}, time.Time{}
		}
		out = append(out, entry)
	}
	return json.Marshal(out)
}
