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
	"bufio"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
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
		Inputs string   `json:"inputs"`
		Module string   `json:"module"`
		Mode   string   `json:"mode"`
		Paths  []string `json:"paths"`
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
	if meta.Module == "fixture.inputs" {
		// A module run that lists its staged inputs (the platform scoring
		// run's e2e, ENG-2708: it has no script form).
		script += "\n#fixture: inputs"
	}
	if meta.Module == "" {
		b, err := os.ReadFile(filepath.Join(dir, "main.py"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "fakepython: main.py:", err)
			return 2
		}
		script = string(b)
	}
	if meta.Mode == "worker" {
		return worker(script, meta.Inputs)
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
		case "paths": // the module folders the real bootstrap appends to sys.path (ENG-2586)
			out["paths"] = append([]string{}, meta.Paths...)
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
		case "stdout":
			fmt.Fprintln(os.Stdout, arg)
		case "spin":
			dieOnCPUSignal()
			x := 0
			for {
				x++
			}
		case "sleep":
			s, _ := strconv.ParseFloat(arg, 64)
			time.Sleep(time.Duration(s * float64(time.Second)))
		case "hog":
			hog()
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
		case "artifact":
			name, size, _ := strings.Cut(arg, " ")
			n, _ := strconv.Atoi(size)
			target := filepath.Join(outDir, filepath.FromSlash(name))
			_ = os.MkdirAll(filepath.Dir(target), 0o700)
			if err := os.WriteFile(target, make([]byte, n), 0o600); err != nil {
				out["artifact_error"] = err.Error()
			}
		case "score":
			b, err := os.ReadFile(filepath.Join(meta.Inputs, arg))
			if err != nil {
				out["score_error"] = err.Error()
				break
			}
			for k, v := range score(b, meta.Inputs) {
				out[k] = v
			}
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

// score is the stand-in for a model's score(rows): rows are objects with a
// numeric "v"; the "model" is the artifact set's model.txt. When a fake
// trained pipeline (pipeline.json) is staged, score is that trained model
// instead (predict).
func score(rows []byte, inputs string) map[string]any {
	if pipe, err := os.ReadFile(filepath.Join(inputs, "pipeline.json")); err == nil {
		return predict(rows, pipe, inputs)
	}
	var rs []map[string]float64
	_ = json.Unmarshal(rows, &rs)
	sum := 0.0
	for _, r := range rs {
		sum += r["v"]
	}
	model, _ := os.ReadFile(filepath.Join(inputs, "model.txt"))
	return map[string]any{"n": len(rs), "sum": sum, "model": string(model)}
}

// predict is a fake trained model for the premium scoring tests (ADR-0165 D7,
// ENG-2383): the fitted pipeline object (pipeline.json: feature order, values
// imputed for missing inputs, centre and scale learned on training rows) and
// the model artifact (model.json: weights and bias) are applied to each row's
// "features" object, and the batch answers {"predictions": [...]} only, one
// per row in order. A training run and a scoring worker that load the same two
// files give bit-identical predictions for identical rows.
func predict(rows, pipe []byte, inputs string) map[string]any {
	var p struct {
		Features []string           `json:"features"`
		Impute   map[string]float64 `json:"impute"`
		Mean     map[string]float64 `json:"mean"`
		Scale    map[string]float64 `json:"scale"`
	}
	var m struct {
		Weights map[string]float64 `json:"weights"`
		Bias    float64            `json:"bias"`
	}
	mb, err := os.ReadFile(filepath.Join(inputs, "model.json"))
	if err != nil || json.Unmarshal(pipe, &p) != nil || json.Unmarshal(mb, &m) != nil {
		return map[string]any{"predict_error": "pipeline.json or model.json unreadable"}
	}
	var rs []struct {
		Features map[string]*float64 `json:"features"`
	}
	if err := json.Unmarshal(rows, &rs); err != nil {
		return map[string]any{"predict_error": err.Error()}
	}
	out := make([]float64, 0, len(rs))
	for _, r := range rs {
		y := m.Bias
		for _, f := range p.Features {
			x, ok := p.Impute[f]
			if v := r.Features[f]; v != nil {
				x, ok = *v, true
			}
			if !ok {
				continue
			}
			s := p.Scale[f]
			if s == 0 {
				s = 1
			}
			y += m.Weights[f] * (x - p.Mean[f]) / s
		}
		out = append(out, y)
	}
	return map[string]any{"predictions": out}
}

// worker is the long-running mode: say ready, then answer each batch line.
// Directives: "connect ADDR" once at start (its result goes into every
// batch), "crash_on N" exits mid-batch N, "sleep_on N S", "hog_on N",
// "error_on N" answers an error, "process" adds the process identity.
func worker(script, inputs string) int {
	dirs := map[string]string{}
	connected := map[string]bool{}
	for _, line := range strings.Split(script, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "#fixture:") {
			continue
		}
		verb, arg, _ := strings.Cut(strings.TrimSpace(strings.TrimPrefix(line, "#fixture:")), " ")
		arg = strings.TrimSpace(arg)
		if verb == "connect" {
			fmt.Fprintf(os.Stderr, "cambrian-sandbox: network attempt: socket.connect (%q,)\n", arg)
			c, err := net.DialTimeout("tcp", arg, 3*time.Second)
			if err == nil {
				_ = c.Close()
			}
			connected[arg] = err == nil
			continue
		}
		dirs[verb] = arg
	}
	proto := os.Stdout
	fmt.Fprintln(proto, `{"ready": true}`)
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 64<<10), 16<<20)
	batch := 0
	for in.Scan() {
		var q struct {
			ID   int64           `json:"id"`
			Rows json.RawMessage `json:"rows"`
		}
		if json.Unmarshal(in.Bytes(), &q) != nil {
			continue
		}
		batch++
		nth := func(verb string) (string, bool) {
			v, ok := dirs[verb]
			if !ok {
				return "", false
			}
			n, rest, _ := strings.Cut(v, " ")
			return rest, n == strconv.Itoa(batch)
		}
		if _, ok := nth("crash_on"); ok {
			fmt.Fprintln(os.Stderr, "fakepython: crashing mid-batch", batch)
			os.Exit(3)
		}
		if rest, ok := nth("sleep_on"); ok {
			sec, _ := strconv.ParseFloat(rest, 64)
			time.Sleep(time.Duration(sec * float64(time.Second)))
		}
		if _, ok := nth("hog_on"); ok {
			hog()
		}
		var ans map[string]any
		if _, ok := nth("error_on"); ok {
			ans = map[string]any{"id": q.ID, "error": "ValueError: planted"}
		} else {
			o := score(q.Rows, inputs)
			for k, v := range connected {
				o["connected:"+k] = v
			}
			if _, ok := dirs["process"]; ok {
				o["process"] = processID
			}
			ans = map[string]any{"id": q.ID, "outputs": o}
		}
		b, _ := json.Marshal(ans)
		fmt.Fprintln(proto, string(b))
	}
	return 0
}

// dieOnCPUSignal makes the stand-in end on SIGXCPU as CPython does. CPython
// keeps the default action, so the CPU-time soft limit (ulimit -t) kills it,
// and bubblewrap reports that as exit 128+SIGXCPU. The Go runtime ignores
// SIGXCPU and cannot restore the default action, so the stand-in exits with
// that code itself (CAMBR-DF186). Signal numbers are platform-specific, so it
// matches the name; Windows has no such signal and never sends one.
func dieOnCPUSignal() {
	c := make(chan os.Signal, 8)
	signal.Notify(c)
	go func() {
		for s := range c {
			n, ok := s.(syscall.Signal)
			if ok && strings.Contains(strings.ToUpper(s.String()), "CPU TIME") {
				fmt.Fprintln(os.Stderr, "fakepython: CPU-time limit:", s)
				os.Exit(128 + int(n))
			}
		}
	}()
}

// hog allocates memory until the run's memory limit stops it, and fails the
// way CPython does. Under a data-segment limit (ulimit -d) CPython's
// allocation fails and it raises MemoryError, exit 1; the Go runtime would
// instead die with "fatal error: out of memory", exit 2 (CAMBR-DF187). So the
// stand-in checks the limit before each allocation and raises MemoryError
// itself. Without such a limit (Windows) the sandbox kills it from outside.
func hog() {
	const chunk = 8 << 20
	limit := dataLimit()
	var keep [][]byte
	for {
		if limit > 0 {
			if dataUsed()+2*chunk > limit {
				fmt.Fprintln(os.Stderr, "Traceback (most recent call last):\nMemoryError")
				os.Exit(1)
			}
		}
		b := make([]byte, chunk)
		for i := range b {
			b[i] = 1
		}
		keep = append(keep, b)
		runtime.KeepAlive(keep)
	}
}

// processID identifies this process across restarts. The PID cannot: under
// bubblewrap every worker is PID 2 of its own PID namespace (CAMBR-DF187).
// 48 random bits fit a JSON number exactly.
var processID = func() int64 {
	var b [6]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never returns an error (Go 1.24+)
	var n int64
	for _, c := range b {
		n = n<<8 | int64(c)
	}
	return n
}()
