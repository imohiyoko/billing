package memory_test

import (
	"testing"

	"github.com/imohiyoko/billing"
	"github.com/imohiyoko/billing/store/memory"
	"github.com/imohiyoko/billing/store/storetest"
)

func TestContract(t *testing.T) {
	storetest.Run(t, func(t *testing.T, c *storetest.Clock) billing.Store {
		s := memory.New()
		s.Now = c.Now
		return s
	})
}
