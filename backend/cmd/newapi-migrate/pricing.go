package main

import (
	"context"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/migration/newapi"
)

func readPriceBook(path string) (newapi.PricingBook, error) {
	var book newapi.PricingBook
	err := readDataJSON(path, &book)
	return book, err
}

func convertPricingFile(path string) (*newapi.PriceBookPlan, error) {
	book, err := readPriceBook(path)
	if err != nil {
		return nil, err
	}
	return newapi.CompilePriceBook(book)
}

func targetPriceBook(path string, write bool, options migrationTargetOptions) (*targetReport, error) {
	book, err := readPriceBook(path)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	access := targetReadOnly
	if write {
		access = targetWrite
	}
	target, err := openMigrationTarget(ctx, options, access)
	if err != nil {
		return nil, err
	}
	defer func() { _ = target.db.Close() }()
	if write {
		return target.report(newapi.ImportPriceBook(ctx, target.db, book))
	}
	return target.report(newapi.VerifyPriceBook(ctx, target.db, book))
}
