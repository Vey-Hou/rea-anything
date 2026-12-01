package cost

import (
	"fmt"
	"math"
)

const tokensPerPricingUnit = 1_000_000

type Rates struct {
	Model                string
	PromptUSDPerMTok     float64
	CacheReadUSDPerMTok  float64
	CompletionUSDPerMTok float64
}

type Usage struct {
	PromptTokens       int64
	CachedPromptTokens int64
	CompletionTokens   int64
}

func (r Rates) Validate() error {
	if r.Model == "" {
		return fmt.Errorf("model is required for pricing")
	}
	for _, value := range []float64{r.PromptUSDPerMTok, r.CacheReadUSDPerMTok, r.CompletionUSDPerMTok} {
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			return fmt.Errorf("token prices must be finite and nonnegative")
		}
	}
	if r.PromptUSDPerMTok == 0 || r.CompletionUSDPerMTok == 0 {
		return fmt.Errorf("input and output token prices must be positive")
	}
	return nil
}

func (u Usage) validate() error {
	if u.PromptTokens < 0 || u.CachedPromptTokens < 0 || u.CompletionTokens < 0 {
		return fmt.Errorf("negative token count in usage %+v", u)
	}
	if u.CachedPromptTokens > u.PromptTokens {
		return fmt.Errorf("cached prompt tokens %d exceed prompt tokens %d", u.CachedPromptTokens, u.PromptTokens)
	}
	return nil
}

func (r Rates) Cost(u Usage) (float64, error) {
	if err := u.validate(); err != nil {
		return 0, err
	}
	uncached := float64(u.PromptTokens - u.CachedPromptTokens)
	total := uncached*r.PromptUSDPerMTok + float64(u.CachedPromptTokens)*r.CacheReadUSDPerMTok + float64(u.CompletionTokens)*r.CompletionUSDPerMTok
	return total / tokensPerPricingUnit, nil
}
