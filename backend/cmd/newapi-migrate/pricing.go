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

func developmentPriceBook(path string, write bool) (*newapi.PriceBookReceipt, error) {
	book, err := readPriceBook(path)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	db, err := openDevelopmentTarget(ctx)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if write {
		return newapi.ImportPriceBook(ctx, db, book)
	}
	return newapi.VerifyPriceBook(ctx, db, book)
}
