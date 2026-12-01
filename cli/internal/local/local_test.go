package local

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "github.com/flyke-org/flyke/api/rest/v1"
	"github.com/flyke-org/flyke/cli/internal/bundle"
	"github.com/flyke-org/flyke/cli/internal/client"
	"github.com/flyke-org/flyke/cli/internal/pyenv"
)

const workflowSource = `
import os

from flyke import Retry, secrets, task, workflow


@workflow
class Agent:
    name: str = "world"

    @task(retry=Retry(attempts=2, delay="50ms"))
    def crash_once(self) -> str:
        if self.ctx.attempt < 2:
            os._exit(7)  # kills the executor: the agent must report it and restart one
        return "survived"

    @task()
    async def greet(self) -> str:
        pw = secrets["pw"]
        print(f"hello {self.name}, the password is {pw}")
        self.log.info("greeting", password=pw)
        return f"hello {self.name}"

    async def run(self) -> dict:
        return {"greet": await self.greet(), "crash": await self.crash_once()}
`

// TestLocalWorkerRunsWorkflows runs workflows end to end on the worker agent
// built into this binary, with code shipped in place and as a bundle.
func TestLocalWorkerRunsWorkflows(t *testing.T) {
	python, err := pyenv.Find("../../..")
	if err != nil {
		t.Skip(err)
	}
	t.Setenv("HOME", t.TempDir()) // ~/.flyke/local.json
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "wf.py"), []byte(workflowSource), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cl, err := Start(ctx, Options{Python: python, WithWorker: true, Slots: 4, Addr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Stop()
	c := client.New(cl.Server.URL(), "", "default")
	sensitive, pw := true, "hunter2222"
	if _, err := c.PutSecret(ctx, false, "pw", v1.SecretSpec{Value: &pw, Sensitive: &sensitive}); err != nil {
		t.Fatal(err)
	}
	m, err := ExtractManifest(ctx, python, filepath.Join(dir, "wf.py")+":Agent", "")
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		Name       string `json:"name"`
		Entrypoint string `json:"entrypoint"`
	}
	_ = json.Unmarshal(m.Manifest, &meta)
	data, err := bundle.Pack(m.Root)
	if err != nil {
		t.Fatal(err)
	}
	up, err := c.UploadBundle(ctx, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}

	for _, src := range []v1.Source{
		{Entrypoint: meta.Entrypoint, LocalRoot: m.Root},
		{Entrypoint: meta.Entrypoint, BundleDigest: up.Digest},
	} {
		wf, err := c.PutWorkflow(ctx, meta.Name, v1.WorkflowSpec{Manifest: m.Manifest, Source: src})
		if err != nil {
			t.Fatal(err)
		}
		run, err := c.StartRun(ctx, wf.Metadata.Name, v1.StartRunRequest{Inputs: json.RawMessage(`{"name":"go"}`)})
		if err != nil {
			t.Fatal(err)
		}
		for !v1.Terminal(run.Status.Phase) {
			if ctx.Err() != nil {
				t.Fatalf("run %s did not finish: %+v", run.Metadata.Name, run.Status)
			}
			time.Sleep(100 * time.Millisecond)
			if run, err = c.GetRun(ctx, run.Metadata.Name); err != nil {
				t.Fatal(err)
			}
		}
		if run.Status.Phase != "Succeeded" {
			t.Fatalf("%+v: phase %s: %+v", src, run.Status.Phase, run.Status.Failure)
		}
		var result map[string]string
		if err := json.Unmarshal(run.Status.Result, &result); err != nil || result["greet"] != "hello go" || result["crash"] != "survived" {
			t.Fatalf("result %s (%v)", run.Status.Result, err)
		}
		logs, err := c.ListLogs(ctx, run.Metadata.Name)
		if err != nil {
			t.Fatal(err)
		}
		var printed, structured bool
		for _, l := range logs {
			if strings.Contains(l.Message, pw) || strings.Contains(string(l.Fields), pw) {
				t.Fatalf("secret leaked into logs: %+v", l)
			}
			printed = printed || (l.Stream == "stdout" && l.Message == "hello go, the password is ********")
			structured = structured || (l.Message == "greeting" && strings.Contains(string(l.Fields), "********"))
		}
		if !printed || !structured {
			t.Fatalf("missing task logs (stdout %v, structured %v): %+v", printed, structured, logs)
		}
	}
	if cl.WorkerExited() {
		t.Fatal("the local worker stopped")
	}
}
