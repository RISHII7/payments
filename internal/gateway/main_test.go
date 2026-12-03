package gateway_test

import (
	"testing"

	"github.com/RISHII7/payments/internal/platform/testkit"
)

var redisURL string

func TestMain(m *testing.M) {
	testkit.Main(m, func(k *testkit.Kit) {
		redisURL = k.Redis()
	})
}
