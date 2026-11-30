package setup

import (
	"bufio"
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"
)

// readHidden reads a secret from the terminal without echoing it.
//
// When stdin is not a terminal the value is read as a normal line: a provisioning script pipes it in,
// and term.ReadPassword on a pipe would block until EOF and swallow the rest of that script's input.
func readHidden(label string) (string, error) {
	fd := int(os.Stdin.Fd())

	if term.IsTerminal(fd) {
		fmt.Print(label)

		b, err := term.ReadPassword(fd)
		fmt.Println()
		if err != nil {
			return "", err
		}

		return strings.TrimSpace(string(b)), nil
	}

	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}

	return strings.TrimSpace(line), nil
}
