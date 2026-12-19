// Package benchtrace emits opt-in measurements without logging prompts or HTTP data.
package benchtrace

import (
	"encoding/json"
	"fmt"
	"os"
	"time"
)

var Enabled = os.Getenv("KAPELL_BENCH_TRACE") == "1"

func Emit(event string, fields any) {
	if Enabled {
		data, err := json.Marshal(fields)
		if err == nil {
			fmt.Fprintf(os.Stderr, "KAPELL_BENCH %s %s\n", event, data)
		}
	}
}

func Start(phase string) func() {
	if !Enabled {
		return func() {}
	}
	started := time.Now()
	return func() {
		Emit("span", struct {
			Phase       string `json:"phase"`
			Nanoseconds int64  `json:"ns"`
		}{phase, time.Since(started).Nanoseconds()})
	}
}
