package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/migration/newapi"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Reuse native config/catalog loading, but pin this offline read to its existing
// local files. No database connection, remote refresh, server or config rewrite.
func auditPricingFile(path string) (any, error) {
	book, err := readPriceBook(path)
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	catalog := filepath.Join(cfg.Pricing.DataDir, "model_pricing.json")
	if _, err = os.Stat(catalog); err != nil {
		return nil, errors.New("native local pricing catalog must already exist; this audit never downloads it")
	}
	evidence := map[string]string{}
	for _, file := range []string{catalog, cfg.Pricing.FallbackFile, cfg.Pricing.OverrideFile} {
		if file == "" {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(data)
		absolute, err := filepath.Abs(file)
		if err != nil {
			return nil, err
		}
		evidence[absolute] = hex.EncodeToString(digest[:])
	}
	offline := *cfg
	offline.Pricing.RemoteURL = ""
	offline.Pricing.HashURL = ""
	offline.Pricing.UpdateIntervalHours = 24 * 365 * 100
	prices := service.NewPricingService(&offline, nil)
	if err = prices.Initialize(); err != nil {
		return nil, err
	}
	defer prices.Stop()
	audit, err := newapi.AuditPriceBookBilling(book, service.NewBillingService(&offline, prices))
	if err != nil {
		return nil, err
	}
	for file, expected := range evidence {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(data)
		if hex.EncodeToString(digest[:]) != expected {
			return nil, errors.New("native pricing files changed during the offline audit; take a stable snapshot and retry")
		}
	}
	return struct {
		*newapi.BillingAudit
		Evidence map[string]string `json:"native_catalog_file_sha256"`
	}{audit, evidence}, nil
}
