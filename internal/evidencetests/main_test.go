package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestParseCargoID(t *testing.T) {
	got, err := parseCargoID("cargo:ticker:bin:config::tests::defaults")
	if err != nil {
		t.Fatalf("parseCargoID: %v", err)
	}
	want := cargoTest{crate: "ticker", target: "bin", test: "config::tests::defaults"}
	if got != want {
		t.Errorf("parseCargoID = %+v, want %+v", got, want)
	}
	for _, bad := range []string{"cargo:ticker:bin", "cargo::bin:x", "cargo:ticker::x", "cargo:ticker:bin:"} {
		if _, err := parseCargoID(bad); err == nil {
			t.Errorf("parseCargoID(%q) accepted", bad)
		}
	}
}

func TestCargoArgsSelectTheTarget(t *testing.T) {
	cases := []struct {
		target  string
		library bool
		want    []string
	}{
		{"lib", true, []string{"test", "-p", "c", "--lib", "--", "--exact", "a::b"}},
		{"bin", false, []string{"test", "-p", "c", "--bins", "--", "--exact", "a::b"}},
		// A program's unit test is in the crate's library once its modules
		// are there.
		{"bin", true, []string{"test", "-p", "c", "--lib", "--bins", "--", "--exact", "a::b"}},
		{"run", false, []string{"test", "-p", "c", "--test", "run", "--", "--exact", "a::b"}},
		{"run", true, []string{"test", "-p", "c", "--test", "run", "--", "--exact", "a::b"}},
	}
	for _, c := range cases {
		got := cargoTest{crate: "c", target: c.target, test: "a::b"}.args(c.library)
		if !slices.Equal(got, c.want) {
			t.Errorf("target %s, library %t: args = %v, want %v", c.target, c.library, got, c.want)
		}
	}
}

func TestACrateHasALibraryWhenItsSourcesHoldALibRs(t *testing.T) {
	root := t.TempDir()
	for _, file := range []string{"crates/both/src/lib.rs", "crates/both/src/main.rs", "crates/program/src/main.rs"} {
		path := filepath.Join(root, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("make the crate's directory: %v", err)
		}
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatalf("write %s: %v", file, err)
		}
	}
	for crate, want := range map[string]bool{"both": true, "program": false, "nope": false} {
		if got := hasLibrary(root, crate); got != want {
			t.Errorf("hasLibrary(%q) = %t, want %t", crate, got, want)
		}
	}
}

func TestCargoStatus(t *testing.T) {
	cases := []struct {
		name   string
		out    string
		failed bool
		want   string
	}{
		{"passed", "running 1 test\ntest logs_lines ... ok\n\ntest result: ok.", false, statusPass},
		{"failed", "running 1 test\ntest logs_lines ... FAILED\n\nfailures:", true, statusFail},
		{"ignored", "test logs_lines ... ignored\n", false, statusSkipped},
		{"another test of that prefix only", "test logs_lines_twice ... ok\n", false, statusMissing},
		{"no test ran", "running 0 tests\n\ntest result: ok. 0 passed", false, statusMissing},
		{"does not compile", "error[E0425]: cannot find value `x`\nerror: could not compile `ticker`", true, statusError},
		{"no such target", "error: no test target named `nope` in `ticker` package", true, statusMissing},
		{"no such crate", "error: package ID specification `nope` did not match any packages", true, statusMissing},
	}
	for _, c := range cases {
		if got := cargoStatus([]byte(c.out), "logs_lines", c.failed); got != c.want {
			t.Errorf("%s: status = %s, want %s", c.name, got, c.want)
		}
	}
}

func TestParseGoID(t *testing.T) {
	got, err := parseGoID("./test/check:TestCheck/the_rust_part")
	if err != nil {
		t.Fatalf("parseGoID: %v", err)
	}
	if want := (goTest{pkg: "./test/check", test: "TestCheck/the_rust_part"}); got != want {
		t.Errorf("parseGoID = %+v, want %+v", got, want)
	}
	for _, bad := range []string{"TestCheck", ":TestCheck", "./test/check:"} {
		if _, err := parseGoID(bad); err == nil {
			t.Errorf("parseGoID(%q) accepted", bad)
		}
	}
}

func TestGoArgsAnchorEveryPartOfTheName(t *testing.T) {
	got := goTest{pkg: "./p", test: "TestA/b.c"}.args()
	want := []string{"test", "./p", "-count=1", "-json", "-run", `^TestA$/^b\.c$`}
	if !slices.Equal(got, want) {
		t.Errorf("args = %v, want %v", got, want)
	}
}

func TestGoStatus(t *testing.T) {
	cases := []struct {
		name   string
		out    string
		failed bool
		want   string
	}{
		{"passed", `{"Action":"run","Test":"TestA"}` + "\n" + `{"Action":"pass","Test":"TestA"}` + "\n" + `{"Action":"pass"}`, false, statusPass},
		{"failed", `{"Action":"fail","Test":"TestA"}` + "\n" + `{"Action":"fail"}`, true, statusFail},
		{"skipped", `{"Action":"skip","Test":"TestA"}`, false, statusSkipped},
		{"only its subtest", `{"Action":"pass","Test":"TestA/sub"}`, false, statusMissing},
		{"no test ran", `{"Action":"pass"}`, false, statusMissing},
		{"does not build", "# pkg\n./x.go:1:1: syntax error\n" + `{"Action":"fail"}`, true, statusError},
		{"build output before the events", "go: downloading x\n" + `{"Action":"pass","Test":"TestA"}`, false, statusPass},
	}
	for _, c := range cases {
		if got := goStatus([]byte(c.out), "TestA", c.failed); got != c.want {
			t.Errorf("%s: status = %s, want %s", c.name, got, c.want)
		}
	}
}
