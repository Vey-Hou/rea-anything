package main

import (
	"fmt"
	"os"
	"rea-anything/server/internal/cost"
	"strconv"
)

func configuredRates(model string) (cost.Rates, error) {
	rates := cost.Rates{Model: model, PromptUSDPerMTok: 0.30, CacheReadUSDPerMTok: 0.006, CompletionUSDPerMTok: 1.20}
	for _, field := range []struct {
		name  string
		value *float64
	}{
		{"DEEPSEEK_INPUT_USD_PER_MTOK", &rates.PromptUSDPerMTok},
		{"DEEPSEEK_CACHE_USD_PER_MTOK", &rates.CacheReadUSDPerMTok},
		{"DEEPSEEK_OUTPUT_USD_PER_MTOK", &rates.CompletionUSDPerMTok},
	} {
		if raw := os.Getenv(field.name); raw != "" {
			value, err := strconv.ParseFloat(raw, 64)
			if err != nil {
				return cost.Rates{}, fmt.Errorf("%s must be a number", field.name)
			}
			*field.value = value
		}
	}
	if err := rates.Validate(); err != nil {
		return cost.Rates{}, err
	}
	return rates, nil
}
