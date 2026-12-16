package gui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yetone/magpie/internal/agent"
)

// #10446: npm has moved the old dsh aside and hasn't put the new one
// in yet. Even with an idle gateway, a click must leave npm time to
// finish. A failed command releases the wait too.
func TestRestartToUpdateWaitsForDSH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script as npm")
	}
	sandboxHome(t)
	var restarts atomic.Int32
	u, exe := startedFrom(t, &restarts)
	u.staged, u.restartGot = exe+".new", u.latest.Version
	if err := os.WriteFile(u.staged, []byte("new magpie"), 0755); err != nil {
		t.Fatal(err)
	}
	old, launch, arranged := updates, relaunchBinary, restartArranged.Swap(false)
	t.Cleanup(func() { updates, relaunchBinary = old, launch; restartArranged.Store(arranged) })
	updates = u
	relaunchBinary = func(string, string, bool, string) error { restarts.Add(1); return nil }
	quick(t, &fakeBusy{}, u)

	prefix := t.TempDir()
	bin := filepath.Join(prefix, "bin")
	entry := filepath.Join(prefix, "lib/node_modules/@deepseek-ai/dsh/lib/bin.js")
	for path, script := range map[string]string{
		entry: "#!/bin/sh\necho 0.3.0-rc.2\n",
		filepath.Join(bin, "npm"): `#!/bin/sh
set -e
cd "${0%/*}"
mv dsh .dsh-old
while [ ! -f release ]; do sleep 0.02; done
exit 1
`,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(entry, filepath.Join(bin, "dsh")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/bin:/usr/bin")
	agent.Rescan()
	t.Cleanup(agent.Rescan)

	w := &quitCount{}
	h := Handler(w, nil)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/agents/cli/dsh", nil))
	}()
	release := sync.OnceFunc(func() {
		if err := os.WriteFile(filepath.Join(bin, "release"), nil, 0600); err != nil {
			t.Error(err)
		}
		<-done
	})
	defer release()
	eventually(t, "npm never moved dsh aside", func() bool {
		_, err := os.Lstat(filepath.Join(bin, ".dsh-old"))
		return err == nil
	})
	if j := postInstall(t, w); !j.Waiting || restarts.Load() != 0 {
		t.Fatalf("restart during dsh upgrade: waiting=%v, launches=%d", j.Waiting, restarts.Load())
	}
	release()
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("failed npm: %d %s", rec.Code, rec.Body)
	}
	eventually(t, "no restart after npm exited", func() bool { return w.quits.Load() == 1 })
	if restarts.Load() != 1 {
		t.Fatalf("launched %d times", restarts.Load())
	}
}

// Even a forced restart waits for the last package manager. Once the
// launch starts, a new CLI change must not slip in before the handover.
func TestRestartWaitsForEveryCLIChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var restarts atomic.Int32
		u, exe := startedFrom(t, &restarts)
		quick(t, &fakeBusy{}, u)
		if err := os.WriteFile(exe, []byte("replacement"), 0755); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if !u.beginCLIChange(httptest.NewRecorder()) {
				t.Fatal("refused a CLI change before restart")
			}
		}
		if !u.json().ChangingCLI {
			t.Fatal("the page was not told about CLI changes")
		}
		if r := u.restartBesideNow("v0.1.2"); r.State != "waiting" || !r.ChangingCLI || !r.Forced {
			t.Fatalf("forced: %+v", r)
		}
		u.endCLIChange()
		time.Sleep(3 * waitTick)
		if restarts.Load() != 0 || u.beginRestart() {
			t.Fatal("restart with the second CLI still changing")
		}
		u.endCLIChange()
		eventually(t, "restart never resumed", func() bool { return restarts.Load() == 1 })
		if !u.beginRestart() {
			t.Fatal("restart refused after both CLIs finished")
		}
		rec := httptest.NewRecorder()
		if u.beginCLIChange(rec) || rec.Code != http.StatusServiceUnavailable {
			t.Fatal("CLI change admitted while launching")
		}
		u.endRestart()
		if !u.beginCLIChange(httptest.NewRecorder()) {
			t.Fatal("a failed launch left CLI changes blocked")
		}
		u.endCLIChange()
	})
}
