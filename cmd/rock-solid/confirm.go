package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

// errNotRun is a confirm answered with anything but y or yes.
var errNotRun = errors.New("not run")

// confirm asks on stdout whether to run a command that loses data, the lines before it saying
// what, unless yes: nil once stdin answers y or yes. A stdin that is a file but no terminal is
// refused unasked, so a script that forgot -yes stops rather than reads its input as the answer.
func confirm(stdin io.Reader, stdout io.Writer, yes bool) error {
	if yes {
		return nil
	}
	if f, ok := stdin.(*os.File); ok {
		if st, err := f.Stat(); err != nil || st.Mode()&os.ModeCharDevice == 0 {
			return errors.New("refused: no terminal to confirm on; run it with -yes to skip the confirm")
		}
	}
	_, _ = fmt.Fprint(stdout, "run it? [y/N] ")
	if ans, _ := bufio.NewReader(stdin).ReadString('\n'); !slices.Contains([]string{"y", "yes"}, strings.ToLower(strings.TrimSpace(ans))) {
		return errNotRun
	}
	return nil
}
