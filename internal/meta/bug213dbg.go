package meta

import (
	"fmt"
	"os"
	"sync"
	"time"
)

var dbgMu sync.Mutex
var dbgLast = map[string]time.Time{}

// Dbg is WIP debug output for #213, to drop.
func Dbg(key string, format string, a ...any) {
	dbgMu.Lock()
	defer dbgMu.Unlock()
	if t, ok := dbgLast[key]; ok && key != "" && time.Since(t) < time.Second {
		return
	}
	dbgLast[key] = time.Now()
	f, err := os.OpenFile("/tmp/bug213.log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		return
	}
	fmt.Fprintf(f, "%s pid=%d %s\n", time.Now().Format("15:04:05.000"), os.Getpid(), fmt.Sprintf(format, a...))
	f.Close()
}
