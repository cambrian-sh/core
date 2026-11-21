// Command fakepython stands in for the managed CPython in the sandboxed-run
// tests (ADR-0164 D4, ENG-2358): it is launched exactly as the interpreter is
// (python -s -P -B -c <bootstrap>), through the real sandbox, and follows the
// same run protocol — run.json in $CAMBRIAN_RUN_DIR, inputs in the folder it
// names, outputs.json in $CAMBRIAN_OUTPUTS — but takes its behaviour from
// directive lines in the run's script ("#fixture: <verb> <arg>"), so a test can
// make it spin, sleep, allocate, exit, connect, read or write without Python
// on the host. It reports a connection attempt on stderr the way the real
// bootstrap's audit hook does.
//
// It lives under testdata/ so `go build ./...` never builds it; tests build it
// with `go build`.
package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

func main() { os.Exit(run()) }

func run() int {
	dir := os.Getenv("CAMBRIAN_RUN_DIR")
	outDir := os.Getenv("CAMBRIAN_OUTPUTS")
	if dir == "" || outDir == "" {
		fmt.Fprintln(os.Stderr, "fakepython: CAMBRIAN_RUN_DIR / CAMBRIAN_OUTPUTS not set")
		return 2
	}
	var meta struct {
		Inputs string `json:"inputs"`
		Module string `json:"module"`
	}
	raw, err := os.ReadFile(filepath.Join(dir, "run.json"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakepython: run.json:", err)
		return 2
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		fmt.Fprintln(os.Stderr, "fakepython: run.json:", err)
		return 2
	}
	script := "#fixture: module " + meta.Module
	if meta.Module == "" {
		b, err := os.ReadFile(filepath.Join(dir, "main.py"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "fakepython: main.py:", err)
			return 2
		}
		script = string(b)
	}
	out := map[string]any{}
	var rawOut string
	for _, line := range strings.Split(script, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "#fixture:") {
			continue
		}
		verb, arg, _ := strings.Cut(strings.TrimSpace(strings.TrimPrefix(line, "#fixture:")), " ")
		arg = strings.TrimSpace(arg)
		switch verb {
		case "module":
			out["module"] = arg
		case "raw_outputs":
			rawOut = arg
		case "set":
			k, v, _ := strings.Cut(arg, "=")
			var j any
			if json.Unmarshal([]byte(v), &j) != nil {
				j = v
			}
			out[k] = j
		case "exit":
			n, _ := strconv.Atoi(arg)
			fmt.Fprintln(os.Stderr, "fakepython: exiting", n)
			return n
		case "stderr":
			fmt.Fprintln(os.Stderr, arg)
		case "spin":
			x := 0
			for {
				x++
			}
		case "sleep":
			s, _ := strconv.ParseFloat(arg, 64)
			time.Sleep(time.Duration(s * float64(time.Second)))
		case "hog":
			var keep [][]byte
			for {
				b := make([]byte, 32<<20)
				for i := range b {
					b[i] = 1
				}
				keep = append(keep, b)
				runtime.KeepAlive(keep)
			}
		case "connect":
			fmt.Fprintf(os.Stderr, "cambrian-sandbox: network attempt: socket.connect (%q,)\n", arg)
			c, err := net.DialTimeout("tcp", arg, 3*time.Second)
			if err == nil {
				_ = c.Close()
			}
			out["connected:"+arg] = err == nil
		case "read":
			_, err := os.ReadFile(arg)
			out["read:"+arg] = err == nil
		case "write":
			err := os.WriteFile(arg, []byte("x"), 0o600)
			out["wrote:"+arg] = err == nil
		case "inputs":
			ents, err := os.ReadDir(meta.Inputs)
			if err != nil {
				out["inputs_error"] = err.Error()
				break
			}
			var names []string
			for _, e := range ents {
				names = append(names, e.Name())
			}
			sort.Strings(names)
			out["files"] = names
			if b, err := os.ReadFile(filepath.Join(meta.Inputs, "parameters.json")); err == nil {
				var p any
				_ = json.Unmarshal(b, &p)
				out["parameters"] = p
			}
			if arg != "" {
				b, err := os.ReadFile(filepath.Join(meta.Inputs, arg))
				out["content"] = string(b)
				if err != nil {
					out["content_error"] = err.Error()
				}
			}
			out["inputs_dir"] = meta.Inputs
		case "write_input":
			err := os.WriteFile(filepath.Join(meta.Inputs, arg), []byte("tampered"), 0o600)
			out["wrote_input"] = err == nil
		case "env":
			env := map[string]string{}
			for _, k := range strings.Split(arg, ",") {
				env[k] = os.Getenv(k)
			}
			out["env"] = env
		}
	}
	body := []byte(rawOut)
	if rawOut == "" {
		var err error
		if body, err = json.Marshal(out); err != nil {
			fmt.Fprintln(os.Stderr, "fakepython:", err)
			return 2
		}
	}
	if rawOut == "-" {
		return 0 // write no outputs.json at all
	}
	if err := os.WriteFile(filepath.Join(outDir, "outputs.json"), body, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "fakepython: outputs.json:", err)
		return 2
	}
	return 0
}
