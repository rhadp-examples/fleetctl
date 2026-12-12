// Command evidencetests runs the tests it is given by identifier and prints,
// on stdout, one JSON line per identifier with the test's status. It is the
// `evidence_tests` command of the specification packages whose tests are not
// all Go tests: `go run ./internal/evidencetests <identifier>...`, from the
// repository's root.
//
// An identifier that starts with `cargo:` is `cargo:<crate>:<target>:<test>`:
// the test named <test>, matched exactly, in the crate's library (`lib`), its
// binaries (`bin`) or the file <target>.rs under its `tests/`, run with
// `cargo test`. A unit test recorded under `bin` is also looked for in the
// crate's library, if it has one: that is where the test of a module is once
// a program's modules have moved into a library. Any other identifier is a
// Go test,
// `<package>:<Test>[/<subtest>]`, run with `go test -count=1`.
//
// The statuses are pass, fail, skipped, missing (no such test) and error (the
// test could not be built or run). Everything the tools print goes to stderr.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// The statuses a test can have.
const (
	statusPass    = "pass"
	statusFail    = "fail"
	statusSkipped = "skipped"
	statusMissing = "missing"
	statusError   = "error"
)

// result is one line of the command's output.
type result struct {
	Test   string `json:"test"`
	Status string `json:"status"`
}

func main() {
	enc := json.NewEncoder(os.Stdout)
	for _, id := range os.Args[1:] {
		if err := enc.Encode(result{Test: id, Status: run(id, os.Stderr)}); err != nil {
			fmt.Fprintln(os.Stderr, "evidencetests:", err)
			os.Exit(1)
		}
	}
}

// run runs the test id names and returns its status; the tool's output goes
// to log.
func run(id string, log io.Writer) string {
	if strings.HasPrefix(id, "cargo:") {
		t, err := parseCargoID(id)
		if err != nil {
			fmt.Fprintln(log, "evidencetests:", err)
			return statusError
		}
		out, runErr := output(log, "cargo", t.args(hasLibrary(".", t.crate))...)
		return cargoStatus(out, t.test, runErr != nil)
	}
	t, err := parseGoID(id)
	if err != nil {
		fmt.Fprintln(log, "evidencetests:", err)
		return statusError
	}
	out, runErr := output(log, "go", t.args()...)
	return goStatus(out, t.test, runErr != nil)
}

// output runs the tool and returns what it wrote to stdout and stderr, which
// it also copies to log.
func output(log io.Writer, tool string, args ...string) ([]byte, error) {
	fmt.Fprintf(log, "evidencetests: %s %s\n", tool, strings.Join(args, " "))
	var buf bytes.Buffer
	cmd := exec.Command(tool, args...)
	cmd.Stdout = io.MultiWriter(&buf, log)
	cmd.Stderr = io.MultiWriter(&buf, log)
	err := cmd.Run()
	return buf.Bytes(), err
}

// cargoTest is a parsed `cargo:` identifier.
type cargoTest struct {
	crate, target, test string
}

// parseCargoID splits `cargo:<crate>:<target>:<test>`; the test's name may
// hold colons of its own.
func parseCargoID(id string) (cargoTest, error) {
	parts := strings.SplitN(id, ":", 4)
	if len(parts) != 4 || parts[0] != "cargo" || parts[1] == "" || parts[2] == "" || parts[3] == "" {
		return cargoTest{}, fmt.Errorf("%q is not cargo:<crate>:<target>:<test>", id)
	}
	return cargoTest{crate: parts[1], target: parts[2], test: parts[3]}, nil
}

// hasLibrary says whether the crate of the workspace at root has a library
// target: cargo refuses `--lib` for a crate without one.
func hasLibrary(root, crate string) bool {
	_, err := os.Stat(filepath.Join(root, "crates", crate, "src", "lib.rs"))
	return err == nil
}

// args are the arguments of the cargo call that runs the test alone; library
// says whether the crate has a library target.
func (t cargoTest) args(library bool) []string {
	args := []string{"test", "-p", t.crate}
	switch t.target {
	case "lib":
		args = append(args, "--lib")
	case "bin":
		if library {
			args = append(args, "--lib")
		}
		args = append(args, "--bins")
	default:
		args = append(args, "--test", t.target)
	}
	return append(args, "--", "--exact", t.test)
}

// cargoStatus reads the status of test from what `cargo test` printed; failed
// says whether cargo exited non-zero.
func cargoStatus(out []byte, test string, failed bool) string {
	prefix := "test " + test + " ... "
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		rest, ok := strings.CutPrefix(sc.Text(), prefix)
		if !ok {
			continue
		}
		switch {
		case strings.HasPrefix(rest, "ok"):
			return statusPass
		case strings.HasPrefix(rest, "FAILED"):
			return statusFail
		case strings.HasPrefix(rest, "ignored"):
			return statusSkipped
		}
	}
	if failed {
		if bytes.Contains(out, []byte("no test target named")) ||
			bytes.Contains(out, []byte("did not match any packages")) {
			return statusMissing
		}
		return statusError
	}
	return statusMissing
}

// goTest is a parsed Go identifier.
type goTest struct {
	pkg, test string
}

// parseGoID splits `<package>:<Test>[/<subtest>]` at its last colon before
// the test's name: a package path holds no colon.
func parseGoID(id string) (goTest, error) {
	pkg, test, ok := strings.Cut(id, ":")
	if !ok || pkg == "" || test == "" {
		return goTest{}, fmt.Errorf("%q is not <package>:<Test>[/<subtest>]", id)
	}
	return goTest{pkg: pkg, test: test}, nil
}

// args are the arguments of the go call that runs the test alone.
func (t goTest) args() []string {
	var pattern []string
	for _, part := range strings.Split(t.test, "/") {
		pattern = append(pattern, "^"+regexp.QuoteMeta(part)+"$")
	}
	return []string{"test", t.pkg, "-count=1", "-json", "-run", strings.Join(pattern, "/")}
}

// goEvent is one line of `go test -json`.
type goEvent struct {
	Action string
	Test   string
}

// goStatus reads the status of test from what `go test -json` printed; failed
// says whether go exited non-zero.
func goStatus(out []byte, test string, failed bool) string {
	status := ""
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var ev goEvent
		if err := dec.Decode(&ev); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			// A line that is not JSON: the build's own output. Skip to
			// the next line.
			rest, _ := io.ReadAll(dec.Buffered())
			_, after, found := bytes.Cut(rest, []byte("\n"))
			if !found {
				break
			}
			dec = json.NewDecoder(bytes.NewReader(after))
			continue
		}
		if ev.Test != test {
			continue
		}
		switch ev.Action {
		case "pass":
			status = statusPass
		case "fail":
			status = statusFail
		case "skip":
			status = statusSkipped
		}
	}
	if status != "" {
		return status
	}
	if failed {
		return statusError
	}
	return statusMissing
}
