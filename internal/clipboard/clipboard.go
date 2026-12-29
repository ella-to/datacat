// Package clipboard copies text to the system clipboard.
package clipboard

import (
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"unicode/utf16"
)

// Copy puts s on the clipboard of the machine the user sits at. It uses the
// platform's clipboard command, or asks the terminal through tty (OSC 52)
// over ssh and where there is no such command. viaTerminal reports the
// latter: a terminal gives no answer, so whether it obeyed is unknown.
func Copy(s string, tty io.Writer) (viaTerminal bool, err error) {
	if os.Getenv("SSH_CONNECTION") == "" && os.Getenv("SSH_TTY") == "" {
		if argv := command(); argv != nil {
			cmd := exec.Command(argv[0], argv[1:]...)
			cmd.Stdin = strings.NewReader(encode(s))
			cmd.Env = append(os.Environ(), "LC_CTYPE=UTF-8") // pbcopy garbles UTF-8 in a C locale
			if err := cmd.Run(); err != nil {
				return false, fmt.Errorf("%s: %w", argv[0], err)
			}
			return false, nil
		}
	}
	_, err = io.WriteString(tty, "\033]52;c;"+base64.StdEncoding.EncodeToString([]byte(s))+"\a")
	return true, err
}

func command() []string {
	var try [][]string
	switch runtime.GOOS {
	case "darwin":
		try = [][]string{{"pbcopy"}}
	case "windows":
		try = [][]string{{"clip"}}
	default:
		if os.Getenv("WAYLAND_DISPLAY") != "" {
			try = append(try, []string{"wl-copy"})
		}
		if os.Getenv("DISPLAY") != "" {
			try = append(try, []string{"xclip", "-selection", "clipboard"}, []string{"xsel", "-ib"})
		}
	}
	for _, argv := range try {
		if _, err := exec.LookPath(argv[0]); err == nil {
			return argv
		}
	}
	return nil
}

// encode converts s to what the command expects: clip.exe only detects
// Unicode in UTF-16 with a byte order mark.
func encode(s string) string {
	if runtime.GOOS != "windows" {
		return s
	}
	var b strings.Builder
	for _, u := range append([]uint16{0xfeff}, utf16.Encode([]rune(s))...) {
		b.WriteByte(byte(u))
		b.WriteByte(byte(u >> 8))
	}
	return b.String()
}
