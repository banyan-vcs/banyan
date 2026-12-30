package cli

// The progress line is off for the whole package: a slow CI machine must not
// add a stderr line to a test asserting one. The progress tests opt back in
// with BANYAN_PROGRESS=always, which shows every phase at once whatever the
// clock does.
import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	os.Setenv("BANYAN_PROGRESS", "never")
	os.Exit(m.Run())
}
