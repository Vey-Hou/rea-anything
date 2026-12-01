package queue

import (
	"context"
	"testing"
)

func TestLocalDefaultsDoNotApplyFreeTierQuotas(t *testing.T) {
	limiter, _ := newLimiter(t, DefaultLimits())
	request := Request{Owner: "local-owner", ClientIP: "127.0.0.1", PlatformKey: true}
	for range 12 {
		pass, err := limiter.Admit(context.Background(), request)
		if err != nil {
			t.Fatal(err)
		}
		if err := limiter.Record(context.Background(), request); err != nil {
			t.Fatal(err)
		}
		pass.Release()
	}
}
