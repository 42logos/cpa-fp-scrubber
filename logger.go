package main

import (
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

const debugLogPath = "/CLIProxyAPI/logs/plugin-scrubber-debug.log"

func dbg(format string, args ...any) {
	cfgMu.RLock()
	on := cur.debugLog
	cfgMu.RUnlock()
	if !on && !strings.HasPrefix(format, ">>>") && !strings.HasPrefix(format, "!!") {
		return
	}
	f, err := os.OpenFile(debugLogPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	line := fmt.Sprintf("["+time.Now().Format("2006-01-02 15:04:05.000")+"] "+format, args...)
	if !strings.HasSuffix(line, "\n") {
		line += "\n"
	}
	_, _ = f.WriteString(line)
}

func dumpHeaders(prefix string, h http.Header) {
	if h == nil {
		dbg("%s(nil)", prefix)
		return
	}
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		dbg("%s%s = %s", prefix, k, strings.Join(h[k], ", "))
	}
}
