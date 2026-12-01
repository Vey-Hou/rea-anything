package main

import "testing"

func TestConfiguredRatesUseLocalPrices(t *testing.T) {
	t.Setenv("DEEPSEEK_INPUT_USD_PER_MTOK", "0.15")
	t.Setenv("DEEPSEEK_CACHE_USD_PER_MTOK", "0.003")
	t.Setenv("DEEPSEEK_OUTPUT_USD_PER_MTOK", "0.60")
	rates, err := configuredRates("deepseek-flash")
	if err != nil || rates.PromptUSDPerMTok != 0.15 || rates.CacheReadUSDPerMTok != 0.003 || rates.CompletionUSDPerMTok != 0.60 {
		t.Fatalf("local prices were not applied: %+v %v", rates, err)
	}
}

func TestConfiguredRatesRejectUnusablePrices(t *testing.T) {
	for _, value := range []string{"NaN", "+Inf", "-1", "0", "unknown"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("DEEPSEEK_INPUT_USD_PER_MTOK", value)
			if _, err := configuredRates("deepseek-flash"); err == nil {
				t.Fatal("accepted a price that cannot enforce a spending limit")
			}
		})
	}
}
