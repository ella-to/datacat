package clipboard

import (
	"encoding/base64"
	"strings"
	"testing"
)

// Over ssh the clipboard command would fill the wrong machine's clipboard.
func TestCopyOverSSHUsesTerminal(t *testing.T) {
	t.Setenv("SSH_CONNECTION", "1.1.1.1 1 2.2.2.2 22")
	var out strings.Builder
	viaTerminal, err := Copy("héllo\n", &out)
	want := "\033]52;c;" + base64.StdEncoding.EncodeToString([]byte("héllo\n")) + "\a"
	if err != nil || !viaTerminal || out.String() != want {
		t.Errorf("via terminal %v, err %v, wrote %q", viaTerminal, err, out.String())
	}
}
