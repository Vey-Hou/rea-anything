package cost

import (
	"errors"
	"fmt"
	"math"
	"sync"
	"time"
)

var (
	ErrRunBudgetExceeded   = errors.New("run budget exceeded")
	ErrTotalBudgetExceeded = errors.New("total budget exceeded")
	ErrDailyBudgetExceeded = errors.New("daily budget exceeded")
)

type Limits struct {
	RunUSD   float64
	DailyUSD float64
	TotalUSD float64
}

func (l Limits) valid() bool {
	for _, value := range []float64{l.RunUSD, l.DailyUSD, l.TotalUSD} {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return false
		}
	}
	return l.RunUSD > 0 && l.DailyUSD >= 0 && l.TotalUSD >= 0 && (l.DailyUSD > 0 || l.TotalUSD > 0)
}

func startOfDay(now time.Time) time.Time {
	year, month, day := now.UTC().Date()
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

func (m *Meter) checkLedger() error {
	spend, err := m.ledger.Spend(startOfDay(m.now()))
	if err != nil {
		return err
	}
	if m.limits.TotalUSD > 0 && spend.Total >= m.limits.TotalUSD {
		return fmt.Errorf("%w: spent %.6f of %.2f", ErrTotalBudgetExceeded, spend.Total, m.limits.TotalUSD)
	}
	if m.limits.DailyUSD > 0 && spend.Since >= m.limits.DailyUSD {
		return fmt.Errorf("%w: spent %.6f of %.2f today", ErrDailyBudgetExceeded, spend.Since, m.limits.DailyUSD)
	}
	return nil
}

type Meter struct {
	mu       sync.Mutex
	task     string
	rates    Rates
	limits   Limits
	ledger   *Ledger
	now      func() time.Time
	spent    float64
	executor string
}

func NewMeter(task string, rates Rates, limits Limits, ledger *Ledger, now func() time.Time) (*Meter, error) {
	if !limits.valid() {
		return nil, fmt.Errorf("a positive run limit and a daily or total limit are required, got %+v", limits)
	}
	meter := &Meter{task: task, rates: rates, limits: limits, ledger: ledger, now: now}
	if err := meter.checkLedger(); err != nil {
		return nil, err
	}
	return meter, nil
}

func (m *Meter) RunsOn(executor string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.executor = executor
}

func (m *Meter) Spent() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.spent
}

func (m *Meter) Record(usage Usage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	amount, err := m.rates.Cost(usage)
	if err != nil {
		return err
	}
	entry := Entry{
		Time:               m.now().UTC(),
		Task:               m.task,
		Model:              m.rates.Model,
		PromptTokens:       usage.PromptTokens,
		CachedPromptTokens: usage.CachedPromptTokens,
		CompletionTokens:   usage.CompletionTokens,
		CostUSD:            amount,
		Executor:           m.executor,
	}
	if err := m.ledger.Append(entry); err != nil {
		return err
	}
	m.spent += amount
	if m.spent >= m.limits.RunUSD {
		return fmt.Errorf("%w: spent %.6f of %.2f", ErrRunBudgetExceeded, m.spent, m.limits.RunUSD)
	}
	return m.checkLedger()
}
