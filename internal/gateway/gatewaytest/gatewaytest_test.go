package gatewaytest_test

import (
	"testing"

	"github.com/Shavell/kbo/internal/gateway/gatewaytest"
	"github.com/Shavell/kbo/internal/store/fs"
)

// The check passes for the file store, which every gateway test uses.
func TestCheckLimitedTransfersOfTheFileStore(t *testing.T) {
	back, err := fs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { back.Close() })
	gatewaytest.CheckLimitedTransfers(t, back, gatewaytest.Options{Rate: 4 << 20, Size: 2 << 20})
}
