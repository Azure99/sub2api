//go:build unit

package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAI429QuotaDeadlineExpiringDuringRuntimeLockWait(t *testing.T) {
	for _, scope := range []string{"source-scoped", "legacy"} {
		t.Run(scope, func(t *testing.T) {
			account := openAITokenSourceAccount()
			var source *OpenAIResultSource
			if scope == "source-scoped" {
				source = &OpenAIResultSource{Selected: account, Credential: account}
			}
			gateway := &OpenAIGatewayService{}
			deadline := time.Now().Add(100 * time.Millisecond)
			lock := gateway.openAIAccountRuntimeBlockLock(account.ID)
			lock.Lock()
			started := make(chan struct{})
			finished := make(chan struct{})
			go func() {
				close(started)
				gateway.BlockOpenAIResultScheduling(source, account, deadline, "429", OpenAIResultMatchOwnerFact)
				close(finished)
			}()
			<-started
			// Mutex waits do not advance synctest's virtual clock.
			time.Sleep(time.Until(deadline) + time.Millisecond)
			lock.Unlock()
			<-finished

			require.False(t, gateway.isOpenAIResultRuntimeBlocked(source, account))
		})
	}
}
