package keploytest

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// useProcTree has the package read the /proc tree at root as the process
// table, on any system, until the test ends.
func useProcTree(t *testing.T, root string) {
	t.Helper()
	oldRoot, oldParent, oldCmdline := procRoot, procParent, procCmdline
	procRoot, procParent, procCmdline = root, procfsParent, procfsCmdline
	t.Cleanup(func() { procRoot, procParent, procCmdline = oldRoot, oldParent, oldCmdline })
}

// fakeProc writes a /proc with process pid's command line.
func fakeProc(t *testing.T, pid string, argv ...string) {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, pid), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, pid, "cmdline"), []byte(strings.Join(argv, "\x00")+"\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	useProcTree(t, root)
}

// go test may run two test binaries at once unless -p is 1, from its command
// line, else GOFLAGS, else its default; a binary go test does not run is not
// checked.
func TestOneTestProcess(t *testing.T) {
	for _, tc := range []struct {
		name   string
		argv   []string
		flags  string
		refuse string
	}{
		{"-p 1", []string{"/usr/local/go/bin/go", "test", "-p", "1", "-json", "./..."}, "", ""},
		{"-p=1 after the packages", []string{"go", "test", "./...", "-p=1"}, "", ""},
		{"-p 4", []string{"go", "test", "-p", "4", "./..."}, "", "up to 4 at once (-p 4)"},
		{"GOFLAGS", []string{"go", "test", "./..."}, "-p=1", ""},
		{"GOFLAGS -p=2", []string{"go", "test", "./..."}, "-p=2", "GOFLAGS -p=2"},
		{"-p after -args is the binary's", []string{"go", "test", "-p", "1", "./...", "-args", "-p", "8"}, "", ""},
		{"-C before test", []string{"go", "-C", "/src", "test", "-p", "1", "./..."}, "", ""},
		{"not go test", []string{"/bin/sh", "-c", "x"}, "", ""},
		{"a program not named go", []string{"/usr/bin/gotest", "test", "-p", "4", "./..."}, "", ""},
		{"go build", []string{"go", "build"}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeProc(t, "77", tc.argv...)
			r := oneTestProcess(func(k string) string {
				if k == "GOFLAGS" {
					return tc.flags
				}
				return ""
			}, 77)
			switch {
			case tc.refuse == "" && r != nil:
				t.Fatalf("refused: %s", r.text())
			case tc.refuse != "" && (r == nil || !strings.Contains(r.text(), tc.refuse)):
				t.Fatalf("got %+v, want a refusal saying %q", r, tc.refuse)
			}
			if r != nil && !strings.Contains(r.text(), "go test -p 1") {
				t.Errorf("the refusal does not name the fix: %s", r.text())
			}
		})
	}
}

// go test's default -p is GOMAXPROCS: refused when above 1.
func TestTheDefaultPIsGOMAXPROCS(t *testing.T) {
	p, from := effectiveP([]string{"./..."}, func(k string) string {
		if k == "GOENV" {
			return "off"
		}
		return ""
	})
	if p != runtime.GOMAXPROCS(0) || !strings.Contains(from, "GOMAXPROCS") {
		t.Fatalf("p %d from %q", p, from)
	}
}

// A go test -exec wrapper sits between cmd/go and the binary: cmd/go is the
// nearest go test among the binary's ancestors.
func TestOneTestProcessFindsGoTestAboveAnExecWrapper(t *testing.T) {
	root := t.TempDir()
	write := func(pid int, ppid int, argv ...string) {
		t.Helper()
		dir := filepath.Join(root, fmt.Sprint(pid))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(strings.Join(argv, "\x00")+"\x00"), 0o644); err != nil {
			t.Fatal(err)
		}
		stat := fmt.Sprintf("%d (%s) S %d 1 1 0 -1", pid, filepath.Base(argv[0]), ppid)
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(77, 66, "/tmp/wrap (x)", "/tmp/go-build/x.test")
	write(66, 55, "go", "test", "-exec", "/tmp/wrap (x)", "-p", "4", "./...")
	// A test binary that another test binary started: the go test above
	// runs that other binary, not this one.
	write(88, 99, "/tmp/go-build/parent.test", "-test.run=X")
	write(99, 55, "go", "test", "-p", "4", "./...")
	useProcTree(t, root)
	r := oneTestProcess(func(string) string { return "" }, 77)
	if r == nil || !strings.Contains(r.text(), "-p 4") {
		t.Fatalf("got %+v, want the -p 4 of the go test above the wrapper refused", r)
	}
	if r := oneTestProcess(func(string) string { return "" }, 88); r != nil {
		t.Fatalf("a binary another test binary started was judged by the go test above it: %s", r.text())
	}
}

// A -p set with go env -w is in cmd/go's env file, which cmd/go does not
// hand the binary: it is read from there.
func TestOneTestProcessReadsGoEnvW(t *testing.T) {
	envFile := filepath.Join(t.TempDir(), "env")
	fakeProc(t, "77", "go", "test", "./...")
	for _, tc := range []struct{ file, refuse string }{
		{"GOFLAGS=-p=1\n", ""},
		{"GOTOOLCHAIN=local\nGOFLAGS=-mod=mod -p=3\n", "go env GOFLAGS -p=3"},
	} {
		if err := os.WriteFile(envFile, []byte(tc.file), 0o644); err != nil {
			t.Fatal(err)
		}
		r := oneTestProcess(func(k string) string {
			if k == "GOENV" {
				return envFile
			}
			return ""
		}, 77)
		switch {
		case tc.refuse == "" && r != nil:
			t.Fatalf("%q refused: %s", tc.file, r.text())
		case tc.refuse != "" && (r == nil || !strings.Contains(r.text(), tc.refuse)):
			t.Fatalf("%q: got %+v, want a refusal saying %q", tc.file, r, tc.refuse)
		}
	}
}

// lacksSymlinkPrivilege says err is Windows refusing os.Symlink to a user
// who holds no SeCreateSymbolicLinkPrivilege (ERROR_PRIVILEGE_NOT_HELD,
// 1314): a standard user, unless Developer Mode is on. Such a user can make
// no symlink, so a row that needs one is not run; any other error is the
// row's failure.
func lacksSymlinkPrivilege(err error) bool {
	var errno syscall.Errno
	return runtime.GOOS == "windows" && errors.As(err, &errno) && errno == 1314
}

// A path that does not exist is resolved through the nearest of its
// directories that does: a symlinked directory it names reads as the
// directory it links to, as a path that exists does, and the missing rest is
// joined on as it is. A path that exists is resolved whole.
func TestRealPathResolvesAMissingPathThroughItsDirectories(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	proj := filepath.Join(root, "proj")
	if err := os.MkdirAll(filepath.Join(proj, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := realPath(filepath.Join(proj, "tests")); got != filepath.Join(proj, "tests") {
		t.Errorf("an existing directory: %q, want %q", got, filepath.Join(proj, "tests"))
	}
	if got, want := realPath(filepath.Join(proj, "tests", "gone", "apps_test.go")), filepath.Join(proj, "tests", "gone", "apps_test.go"); got != want {
		t.Errorf("a missing file in a missing directory: %q, want %q", got, want)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(proj, link); err != nil {
		if lacksSymlinkPrivilege(err) {
			t.Skipf("the symlink rows are not run: %v", err)
		}
		t.Fatal(err)
	}
	if got := realPath(link); got != proj {
		t.Errorf("an existing symlink: %q, want %q", got, proj)
	}
	if got, want := realPath(filepath.Join(link, "tests", "gone", "apps_test.go")), filepath.Join(proj, "tests", "gone", "apps_test.go"); got != want {
		t.Errorf("a missing file under a symlinked directory: %q, want %q", got, want)
	}
}

func TestPackageKey(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(root, "orders")
	if err := os.Mkdir(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(pkg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })
	key, dir, err := packageKey(root)
	if err != nil || key != "orders" || dir != pkg {
		t.Fatalf("key %q dir %q err %v", key, dir, err)
	}
	if _, _, err := packageKey(""); err == nil || !strings.Contains(err.Error(), envProject) {
		t.Fatalf("a run without a project: %v", err)
	}
	if _, _, err := packageKey(filepath.Join(root, "elsewhere")); err == nil || !strings.Contains(err.Error(), "outside the keploy project") {
		t.Fatalf("a package outside the project: %v", err)
	}
}

func TestAListingRunsInert(t *testing.T) {
	got := claimRun(func(k string) string {
		if k == envAgent {
			return "http://127.0.0.1:1"
		}
		return ""
	}, []string{"x.test", "-test.list=."}, 7, 1)
	if got.mode != inert {
		t.Fatalf("got %+v", got)
	}
}

func TestListing(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want bool
	}{
		{"no args", nil, false},
		{"program only", []string{"x.test"}, false},
		{"single-dash equals pattern", []string{"x.test", "-test.list=."}, true},
		{"double-dash equals pattern", []string{"x.test", "--test.list=."}, true},
		{"single-dash space pattern", []string{"x.test", "-test.list", "."}, true},
		{"double-dash space pattern", []string{"x.test", "--test.list", "."}, true},
		{"pattern with equals", []string{"x.test", "-test.list=a=b"}, true},
		{"empty equals", []string{"x.test", "-test.list="}, false},
		{"double-dash empty equals", []string{"x.test", "--test.list="}, false},
		{"empty space arg", []string{"x.test", "-test.list", ""}, false},
		{"double-dash empty space arg", []string{"x.test", "--test.list", ""}, false},
		{"missing value", []string{"x.test", "-test.list"}, false},
		{"repeated pattern then empty equals", []string{"x.test", "-test.list=.", "-test.list="}, false},
		{"repeated pattern then empty space", []string{"x.test", "-test.list=.", "-test.list", ""}, false},
		{"repeated empty then pattern", []string{"x.test", "-test.list=", "-test.list=."}, true},
		{"repeated empty space then pattern", []string{"x.test", "-test.list", "", "-test.list", "."}, true},
		{"repeated pattern then missing value", []string{"x.test", "-test.list=.", "-test.list"}, false},
		{"positional test.list", []string{"x.test", "test.list"}, false},
		{"positional test.list=.", []string{"x.test", "test.list=."}, false},
		{"positional before flag", []string{"x.test", "pos", "-test.list=."}, false},
		{"single dash before flag", []string{"x.test", "-", "-test.list=."}, false},
		{"after flag terminator", []string{"x.test", "--", "-test.list=."}, false},
		{"pattern before flag terminator", []string{"x.test", "-test.list=.", "--", "-test.list="}, true},
		{"triple dash invalid flag", []string{"x.test", "---test.list=."}, false},
		{"value of -test.run equals", []string{"x.test", "-test.run=-test.list=."}, false},
		{"value of -test.run space", []string{"x.test", "-test.run", "-test.list=."}, false},
		{"value of -test.run positional-like", []string{"x.test", "-test.run", "test.list"}, false},
		{"bool flag before -test.list", []string{"x.test", "-test.v", "-test.list=."}, true},
		{"unknown flag before -test.list", []string{"x.test", "-custom", "-test.list=."}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := listing(tc.args); got != tc.want {
				t.Fatalf("listing(%q) = %v, want %v", tc.args, got, tc.want)
			}
		})
	}
}

func TestListFlagEnforcesAgentVerdict(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		wantInert bool
	}{
		{"empty equals", []string{"-test.list="}, false},
		{"empty space", []string{"-test.list", ""}, false},
		{"repeated pattern then empty", []string{"-test.list=.", "-test.list="}, false},
		{"positional test.list", []string{"test.list"}, false},
		{"after terminator", []string{"--", "-test.list=."}, false},
		{"real list pattern", []string{"-test.list=."}, true},
		{"repeated empty then pattern", []string{"-test.list=", "-test.list=."}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newFakeAgent(t)
			a.onEnd("TestChildBody", fail("mock verdict failed"))
			r := runChild(t, a.active(), "", "^TestChildBody$", tc.args...)
			if tc.wantInert {
				if r.code != 0 || strings.Contains(r.out, bodyRan) || !strings.Contains(r.out, "TestChildBody") {
					t.Fatalf("exit %d, want list output without running body:\n%s", r.code, r.out)
				}
				if got := a.claimed(); len(got) != 0 {
					t.Fatalf("claims %v, want none", got)
				}
				if got := a.got(); len(got) != 0 {
					t.Fatalf("calls %v, want none", got)
				}
				return
			}
			if r.code == 0 || r.status("TestChildBody") != "FAIL" || !strings.Contains(r.out, bodyRan) || !strings.Contains(r.out, "mock verdict failed") {
				t.Fatalf("exit %d, status %q, want FAIL with agent verdict:\n%s", r.code, r.status("TestChildBody"), r.out)
			}
			if got := a.claimed(); len(got) != 1 {
				t.Fatalf("claims %v, want 1 claim", got)
			}
			if got := strings.Join(a.got(), "; "); got != "begin TestChildBody; end TestChildBody passed" {
				t.Fatalf("calls %q, want begin and end for TestChildBody", got)
			}
		})
	}
}

// A go test that would run two test binaries at once is refused before the
// claim, and the refusal is told to keploy's agent, so the run's verdict
// names it. An agent that does not take it (an older keploy) leaves the
// refusal as it was, saying keploy was not told.
func TestARefusedTestProcessTellsTheAgent(t *testing.T) {
	t.Setenv(envTestPID, "") // claimRun exports it
	t.Setenv(envTestClaimed, "")
	fakeProc(t, "77", "go", "test", "-p", "2", "./...")
	want := "keploy: keploy runs one test process at a time in this release, and go test runs up to 2 at once (-p 2): " +
		"add -p 1 (go test -p 1 -json ./...); parallel test workers arrive in a later keploy release"
	for _, tc := range []struct {
		name   string
		status int
		body   string
		told   bool
	}{
		{"the agent takes it", 200, `{"v":1,"status":"ok"}`, true},
		{"an agent without /agent/refusal", 404, "404 page not found", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var calls []string
			var sent map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				calls = append(calls, r.URL.Path+" "+r.Header.Get("Authorization"))
				raw, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(raw, &sent)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(srv.Close)
			env := map[string]string{envAgent: srv.URL, envToken: "tok", envProject: t.TempDir()}
			j := claimRun(func(k string) string { return env[k] }, []string{"x.test"}, 4242, 77)
			if j.mode != refused || !strings.HasPrefix(j.refusal, want) {
				t.Fatalf("got %+v, want refused with %q", j, want)
			}
			if told := j.refusal == want; told != tc.told {
				t.Fatalf("refusal %q: told the agent %v, want %v", j.refusal, told, tc.told)
			}
			if !tc.told && !strings.Contains(j.refusal, "keploy's agent was not told") {
				t.Fatalf("refusal %q does not say keploy was not told", j.refusal)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(calls) != 1 || calls[0] != pathRefusal+" Bearer tok" {
				t.Fatalf("calls %q, want one %s with the token, and no claim", calls, pathRefusal)
			}
			if sent["code"] != codeOneTestProcess || sent["remedy"] != "add -p 1 (go test -p 1 -json ./...); parallel test workers arrive in a later keploy release" ||
				!strings.Contains(fmt.Sprint(sent["message"]), "up to 2 at once (-p 2)") {
				t.Fatalf("sent %v", sent)
			}
		})
	}
}

// Without -v or -json a skip would be invisible; shuffling and fuzzing are
// not judged.
func TestTestFlagsRefusal(t *testing.T) {
	set := func(name, v string) {
		t.Helper()
		f := flag.Lookup(name)
		old := f.Value.String()
		if err := f.Value.Set(v); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Value.Set(old) })
	}
	set("test.v", "true")
	if why := testFlagsRefusal(); why != "" {
		t.Fatalf("-v refused: %s", why)
	}
	set("test.shuffle", "on")
	if why := testFlagsRefusal(); !strings.Contains(why, "-shuffle") {
		t.Fatalf("shuffle: %q", why)
	}
	set("test.shuffle", "off")
	set("test.fuzz", "FuzzX")
	if why := testFlagsRefusal(); !strings.Contains(why, "-fuzz") {
		t.Fatalf("fuzz: %q", why)
	}
	set("test.fuzz", "")
	set("test.v", "false")
	if why := testFlagsRefusal(); !strings.Contains(why, "-v or -json") {
		t.Fatalf("no -v: %q", why)
	}
}

// keepParallel restores this process's -test.parallel after a test whose
// claimRun joins in-process, which sets keploy's.
func keepParallel(t *testing.T) {
	t.Helper()
	testing.Init()
	f := flag.Lookup("test.parallel")
	prev := f.Value.String()
	t.Cleanup(func() { _ = f.Value.Set(prev) })
}

// A test binary keploy's Go launcher (keploy-go-exec) started has its claim
// already: the launcher made it for this process (KEPLOY_TEST_CLAIMED names
// it) before exec'ing it. The package claims nothing and refuses no go test
// the launcher checked, though go test runs with -p 2 here and the run is
// frozen, which only the launcher applies.
func TestAnInheritedClaimIsNotMadeAgain(t *testing.T) {
	// A claimRun that set the markers would leave them in this process.
	t.Setenv(envTestPID, "")
	t.Setenv(envTestClaimed, "")
	keepParallel(t)
	fakeProc(t, "77", "go", "test", "-p", "2", "./...")
	var mu sync.Mutex
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.URL.Path)
		mu.Unlock()
		_, _ = io.WriteString(w, `{"v":1,"instance":"run","timeFile":"/tmp/kclk1/t"}`)
	}))
	t.Cleanup(srv.Close)
	// Only KEPLOY_TEST_CLAIMED says the claim was inherited; the processes the
	// binary starts are its members whatever KEPLOY_TEST_PID it was given.
	env := map[string]string{envAgent: srv.URL, envToken: "tok", envProject: t.TempDir(), envTestClaimed: "4242"}
	j := claimRun(func(k string) string { return env[k] }, []string{"x.test"}, 4242, 77)
	if got := os.Getenv(envTestPID); got != "4242" {
		t.Fatalf("KEPLOY_TEST_PID=%q, want this pid: the processes it starts are members", got)
	}
	if j.mode != active || j.url != srv.URL || j.token != "tok" {
		t.Fatalf("got %+v, want the run joined through the launcher's claim", j)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 0 {
		t.Fatalf("called the agent %v: the launcher's claim is this process's", calls)
	}
}

// A binary that claims the run itself marks the processes it starts as
// members (KEPLOY_TEST_PID) before it claims, so a helper of a refused binary
// stays inert too; it marks the run as claimed by its pid
// (KEPLOY_TEST_CLAIMED) only once the agent took the claim, so an image a
// refused binary execs claims again, and is refused again. A claim whose
// answer freezes the clock, which only keploy's Go launcher applies, is
// refused, and the refusal is told to the agent, so keploy's verdict names it.
func TestTheMarkersOfAClaimedAndOfARefusedBinary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		claim    string
		claimed  string
		calls    string
		refusal  string
		joinedAs mode
	}{
		{"taken", `{"v":1,"instance":"run","timeFile":""}`, "4242", pathInstance, "", active},
		{"a frozen clock", `{"v":1,"instance":"run","timeFile":"/tmp/kclk1/t"}`, "", pathInstance + " " + pathRefusal, "keploy: this keploy run freezes its tests' clock", refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envTestPID, "")
			t.Setenv(envTestClaimed, "")
			keepParallel(t)
			fakeProc(t, "77", "go", "test", "-p", "1", "./...")
			var mu sync.Mutex
			var calls []string
			var sent map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				calls = append(calls, r.URL.Path)
				if r.URL.Path == pathRefusal {
					raw, _ := io.ReadAll(r.Body)
					_ = json.Unmarshal(raw, &sent)
					_, _ = io.WriteString(w, `{"v":1,"status":"ok"}`)
					return
				}
				_, _ = io.WriteString(w, tc.claim)
			}))
			t.Cleanup(srv.Close)
			// The project is the root, so this process's directory is in it.
			env := map[string]string{envAgent: srv.URL, envToken: "tok", envProject: "/"}
			j := claimRun(func(k string) string { return env[k] }, []string{"x.test"}, 4242, 77)
			if j.mode != tc.joinedAs || !strings.HasPrefix(j.refusal, tc.refusal) || strings.Contains(j.refusal, "was not told") {
				t.Fatalf("got %+v", j)
			}
			if got := os.Getenv(envTestPID); got != "4242" {
				t.Fatalf("KEPLOY_TEST_PID=%q, want this pid: the processes it starts are members, refused or not", got)
			}
			if got := os.Getenv(envTestClaimed); got != tc.claimed {
				t.Fatalf("KEPLOY_TEST_CLAIMED=%q, want %q", got, tc.claimed)
			}
			mu.Lock()
			defer mu.Unlock()
			if strings.Join(calls, " ") != tc.calls {
				t.Fatalf("calls %v, want %s", calls, tc.calls)
			}
			if tc.joinedAs == refused && (sent["code"] != "clock_not_frozen" || !strings.Contains(fmt.Sprint(sent["remedy"]), "keploy-go-exec <test binary> -test.v")) {
				t.Fatalf("told the agent %v", sent)
			}
		})
	}
}

// standInLauncher stands in the process table for the launcher marker rows:
// process 4242's parent as the table answers it, and each process's creation
// time.
func standInLauncher(t *testing.T, parent int, parentOK bool, created map[int]int64) {
	t.Helper()
	oldParent, oldCreated := procParent, procCreated
	procParent = func(pid int) (int, bool) {
		if pid != 4242 {
			return 0, false
		}
		return parent, parentOK
	}
	procCreated = func(pid int) (int64, bool) {
		c, ok := created[pid]
		return c, ok
	}
	t.Cleanup(func() { procParent, procCreated = oldParent, oldCreated })
}

// On Windows keploy's Go launcher creates the test binary as its child,
// claims the run for the child's pid and names itself, by pid and creation
// time, in KEPLOY_TEST_LAUNCHER. Only the launcher's direct child, whose
// parent is that process created at that time, takes the claim as its own;
// a binary whose parent is any other process claims the run itself, so a
// stale or reused marker never leaves it unjudged. Either way the marker is
// gone from the processes it starts, and the run is marked as this pid's.
func TestALauncherMarkerClaimsOnlyForItsDirectChild(t *testing.T) {
	for _, tc := range []struct {
		name     string
		marker   string
		parent   int
		parentOK bool
		created  map[int]int64
		claims   bool
	}{
		{"the launcher's child", "900:5555", 900, true, map[int]int64{900: 5555}, false},
		{"a marker with spaces around it", " 900:5555\t", 900, true, map[int]int64{900: 5555}, false},
		{"no marker", "", 900, true, map[int]int64{900: 5555}, true},
		{"a launcher pid another process took", "900:5555", 900, true, map[int]int64{900: 6666}, true},
		{"a launcher above the parent", "900:5555", 901, true, map[int]int64{900: 5555, 901: 7777}, true},
		{"a parent the table did not answer for", "900:5555", 900, false, map[int]int64{900: 5555}, true},
		{"a parent whose creation time is unread", "900:0", 900, true, map[int]int64{}, true},
		{"a malformed marker", "900", 900, true, map[int]int64{900: 5555}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envTestPID, "")
			t.Setenv(envTestClaimed, "")
			t.Setenv(envTestLauncher, "inherited")
			keepParallel(t)
			fakeProc(t, "77", "go", "test", "-p", "1", "./...")
			standInLauncher(t, tc.parent, tc.parentOK, tc.created)
			var mu sync.Mutex
			var calls []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				calls = append(calls, r.URL.Path)
				mu.Unlock()
				_, _ = io.WriteString(w, `{"v":1,"instance":"run","timeFile":""}`)
			}))
			t.Cleanup(srv.Close)
			env := map[string]string{envAgent: srv.URL, envToken: "tok", envProject: "/", envTestLauncher: tc.marker}
			j := claimRun(func(k string) string { return env[k] }, []string{"x.test"}, 4242, 77)
			if j.mode != active || j.url != srv.URL {
				t.Fatalf("got %+v, want the run joined", j)
			}
			mu.Lock()
			got := strings.Join(calls, " ")
			mu.Unlock()
			if want := map[bool]string{true: pathInstance, false: ""}[tc.claims]; got != want {
				t.Fatalf("called the agent %q, want %q", got, want)
			}
			if v, ok := os.LookupEnv(envTestLauncher); ok {
				t.Fatalf("KEPLOY_TEST_LAUNCHER=%q is left for the processes this one starts", v)
			}
			if os.Getenv(envTestPID) != "4242" || os.Getenv(envTestClaimed) != "4242" {
				t.Fatalf("KEPLOY_TEST_PID=%q KEPLOY_TEST_CLAIMED=%q, want this pid in both", os.Getenv(envTestPID), os.Getenv(envTestClaimed))
			}
		})
	}
}
