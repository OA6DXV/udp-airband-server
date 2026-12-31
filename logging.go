package main

import (
	"fmt"
	"github.com/OA6DXV/udp-airband-server/internal/config"
	"golang.org/x/term"
	"os"
	"slices"
	"strings"
	"time"
)

var logging config.Config
var priorities = map[string]int{"off": 5, "error": 4, "warn": 3, "info": 2, "debug": 1}

func logf(level, format string, args ...any) {
	if priorities[level] < priorities[logging.Level] {
		return
	}
	prefix := strings.ToUpper(level) + " "
	if logging.Timestamps {
		prefix = time.Now().Format(time.RFC3339Nano) + " " + prefix
	}
	f := os.Stdout
	if level == "warn" || level == "error" {
		f = os.Stderr
		if logging.Colors {
			color := "33"
			if level == "error" {
				color = "31"
			}
			prefix = "\033[" + color + "m" + prefix + "\033[0m"
		}
	}
	fmt.Fprintln(f, prefix+fmt.Sprintf(format, args...))
}
func logFields(level, event string, fields object) {
	if priorities[level] < priorities[logging.Level] {
		return
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	b.WriteString(event)
	for _, k := range keys {
		value := fmt.Sprint(fields[k])
		if strings.ContainsAny(value, " ,\r\n\t") {
			value = fmt.Sprintf("%q", value)
		}
		fmt.Fprintf(&b, " %s=%s", k, value)
	}
	logf(level, "%s", b.String())
}
func runtimeMode() string {
	for _, k := range []string{"INVOCATION_ID", "JOURNAL_STREAM", "SYSTEMD_EXEC_PID"} {
		if os.Getenv(k) != "" {
			return "systemd"
		}
	}
	if term.IsTerminal(0) || term.IsTerminal(1) || term.IsTerminal(2) {
		return "console"
	}
	return "unknown"
}
