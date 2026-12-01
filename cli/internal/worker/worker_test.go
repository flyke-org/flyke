package worker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	workerv1 "github.com/flyke-org/flyke/api/gen/flyke/worker/v1"
)

func TestRedactorMasksPlainAndPythonJSONForms(t *testing.T) {
	r := &redactor{}
	r.Add(`pa"ss-wörd`)
	r.Add("abc") // too short to mask
	if got := r.Redact(`login with pa"ss-wörd ok, abc`); got != "login with ******** ok, abc" {
		t.Fatalf("plain: %q", got)
	}
	// json.dumps({"pw": 'pa"ss-wörd'}) in Python (ensure_ascii=True).
	if got := r.Redact("{\"pw\": \"pa\\\"ss-w\\u00f6rd\"}"); got != `{"pw": "********"}` {
		t.Fatalf("json: %q", got)
	}
}

func TestPyJSONEscape(t *testing.T) {
	for in, want := range map[string]string{
		"plain":      "plain",
		"a\"b\\c":    `a\"b\\c`,
		"tab\tnl\n":  `tab\tnl\n`,
		"\x01":       `\u0001`,
		"é":          "\\u00e9",
		"😀":          "\\ud83d\\ude00",
		"del\x7fete": "del\x7fete",
	} {
		if got := pyJSONEscape(in); got != want {
			t.Errorf("pyJSONEscape(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLogShipperSequencesRedactsAndKeepsRecordsOnFailure(t *testing.T) {
	var pushed [][]*workerv1.LogRecord
	fail := true
	s := newLogShipper(func(_ context.Context, recs []*workerv1.LogRecord) error {
		if fail {
			return context.DeadlineExceeded
		}
		pushed = append(pushed, recs)
		return nil
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r := &redactor{}
	r.Add("hunter22")
	s.Add("run", "work", 2, "info", "password=hunter22", `{"token": "hunter22"}`, "", r)
	s.Add("run", "work", 2, "info", "second", "", "stdout", r)
	s.Flush(context.Background())
	if len(pushed) != 0 || len(s.buf) != 2 {
		t.Fatalf("records must be kept after a failed push: %d buffered", len(s.buf))
	}
	fail = false
	s.Flush(context.Background())
	if len(pushed) != 1 || len(pushed[0]) != 2 {
		t.Fatalf("pushed %v", pushed)
	}
	a, b := pushed[0][0], pushed[0][1]
	if strings.Contains(a.Message, "hunter22") || strings.Contains(a.FieldsJson, "hunter22") {
		t.Fatalf("not redacted: %v", a)
	}
	if a.Seq != 1 || b.Seq != 2 || a.Stream != "log" || b.Stream != "stdout" || a.Attempt != 2 {
		t.Fatalf("unexpected records: %v %v", a, b)
	}
}

func TestParseLabels(t *testing.T) {
	got, err := ParseLabels(" region=eu, gpu=, ")
	if err != nil || len(got) != 2 || got["region"] != "eu" || got["gpu"] != "" {
		t.Fatalf("got %v, %v", got, err)
	}
	if _, err := ParseLabels("novalue"); err == nil {
		t.Fatal("expected an error")
	}
}

func TestStateRoundTripIsPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if st, err := LoadState(dir); st != nil || err != nil {
		t.Fatalf("empty dir: %v %v", st, err)
	}
	want := &State{URL: "http://cp", WorkerName: "w", Credential: "c", Labels: map[string]string{"a": "b"}, HeartbeatInterval: 5}
	if err := SaveState(dir, want); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, "credentials.json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, %v", info.Mode(), err)
	}
	got, err := LoadState(dir)
	if err != nil || got.WorkerName != "w" || got.Credential != "c" || got.Labels["a"] != "b" {
		t.Fatalf("got %+v, %v", got, err)
	}
	if err := RemoveState(dir); err != nil {
		t.Fatal(err)
	}
	if st, _ := LoadState(dir); st != nil {
		t.Fatal("state not removed")
	}
}

type entry struct {
	hdr  tar.Header
	body string
}

func tarGz(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := e.hdr
		h.Size = int64(len(e.body))
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func digestOf(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func TestBundleCacheFetchesOnceAndVerifies(t *testing.T) {
	data := tarGz(t,
		entry{hdr: tar.Header{Name: "pkg/", Typeflag: tar.TypeDir, Mode: 0o755}},
		entry{hdr: tar.Header{Name: "pkg/wf.py", Typeflag: tar.TypeReg}, body: "print('hi')\n"},
		entry{hdr: tar.Header{Name: "run.sh", Typeflag: tar.TypeReg, Mode: 0o755}, body: "#!/bin/sh\n"},
	)
	fetches := 0
	c := newBundleCache(t.TempDir(), func(context.Context, string) ([]byte, error) { fetches++; return data, nil })
	d := digestOf(data)
	for range 2 {
		p, err := c.Path(context.Background(), d)
		if err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(filepath.Join(p, "pkg", "wf.py")); err != nil || string(b) != "print('hi')\n" {
			t.Fatalf("content %q, %v", b, err)
		}
		if st, _ := os.Stat(filepath.Join(p, "run.sh")); st.Mode().Perm()&0o100 == 0 {
			t.Fatal("executable bit lost")
		}
	}
	if fetches != 1 {
		t.Fatalf("fetched %d times", fetches)
	}
	other := "sha256:" + strings.Repeat("0", 64)
	if _, err := c.Path(context.Background(), other); err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("expected a digest mismatch, got %v", err)
	}
	if _, err := c.Path(context.Background(), "md5:abc"); err == nil {
		t.Fatal("expected an invalid digest error")
	}
}

func TestExtractRefusesUnsafeEntries(t *testing.T) {
	for name, e := range map[string]entry{
		"dotdot":   {hdr: tar.Header{Name: "../evil.py", Typeflag: tar.TypeReg}},
		"absolute": {hdr: tar.Header{Name: "/etc/evil", Typeflag: tar.TypeReg}},
		"symlink":  {hdr: tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}},
		"hardlink": {hdr: tar.Header{Name: "hard", Typeflag: tar.TypeLink, Linkname: "x"}},
		"device":   {hdr: tar.Header{Name: "dev", Typeflag: tar.TypeChar}},
	} {
		t.Run(name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "out")
			if err := extract(tarGz(t, e), dest); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestSystemdUnit(t *testing.T) {
	keys := func(unit string) map[string][]string {
		out := map[string][]string{}
		for _, line := range strings.Split(unit, "\n") {
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
				continue
			}
			k, v, _ := strings.Cut(line, "=")
			out[k] = append(out[k], v)
		}
		return out
	}
	u := keys(SystemdUnit(UnitOptions{Binary: "/usr/local/bin/flyke", Python: "/opt/flyke/bin/python",
		User: "flyke", StateDir: "/var/lib/flyke-worker", StopTimeout: "5min"}))
	if got := u["ExecStart"]; len(got) != 1 || got[0] != "/usr/local/bin/flyke worker start --state-dir /var/lib/flyke-worker --python /opt/flyke/bin/python" {
		t.Fatalf("ExecStart %v", got)
	}
	if u["User"][0] != "flyke" || u["StateDirectory"][0] != "flyke-worker" || u["RestartPreventExitStatus"][0] != "2 3" ||
		u["TimeoutStopSec"][0] != "5min" || u["WantedBy"][0] != "multi-user.target" {
		t.Fatalf("unit %v", u)
	}
	u = keys(SystemdUnit(UnitOptions{Binary: "/b/flyke", User: "ci", StateDir: "/srv/flyke", StopTimeout: "1min"}))
	if _, ok := u["StateDirectory"]; ok {
		t.Fatal("StateDirectory outside /var/lib")
	}
	if u["ExecStart"][0] != "/b/flyke worker start --state-dir /srv/flyke" || u["User"][0] != "ci" {
		t.Fatalf("unit %v", u)
	}
}
