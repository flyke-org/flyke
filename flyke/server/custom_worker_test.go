package server_test

// A worker is any process that speaks flyke.worker.v1. This test is one: a
// worker for a made-up "node" runtime, written with nothing but net/http and
// JSON (no generated client, no Flyke package), runs a workflow end to end.
// The control plane must never need more than that from a worker.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	v1 "github.com/flyke-org/flyke/api/rest/v1"
	"github.com/flyke-org/flyke/flyke/server"
)

// jsonWorker is a minimal worker over Connect's HTTP/1.1 + JSON mapping.
type jsonWorker struct {
	t          *testing.T
	url        string
	credential string
}

func (w *jsonWorker) call(method string, body any) map[string]any {
	w.t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, w.url+"/flyke.worker.v1.WorkerService/"+method, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if w.credential != "" {
		req.Header.Set("Authorization", "Bearer "+w.credential)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != http.StatusOK {
		w.t.Fatalf("%s: HTTP %d: %v", method, resp.StatusCode, out)
	}
	return out
}

func (w *jsonWorker) poll(wait int) []any {
	w.t.Helper()
	out := w.call("Poll", map[string]any{"maxItems": 1, "waitSeconds": wait})
	items, _ := out["assignments"].([]any)
	return items
}

func (w *jsonWorker) pollOne() map[string]any {
	w.t.Helper()
	items := w.poll(5)
	if len(items) != 1 {
		w.t.Fatalf("expected 1 assignment, got %v", items)
	}
	return items[0].(map[string]any)
}

func jsonPayload(v any) map[string]string {
	b, _ := json.Marshal(v)
	return map[string]string{"encoding": "json/plain", "data": base64.StdEncoding.EncodeToString(b)}
}

func TestAnyProcessSpeakingTheProtocolIsAWorker(t *testing.T) {
	srv, err := server.New(server.Config{
		Addr: "127.0.0.1:0", DatabaseURL: dbURL(t), InMemory: true, ResyncInterval: 50 * time.Millisecond,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	h := &harness{t: t, srv: srv}

	join := func(runtime string) *jsonWorker {
		token, err := srv.CreateJoinToken(context.Background(), "default", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		w := &jsonWorker{t: t, url: srv.URL()}
		reg := w.call("Register", map[string]any{
			"joinToken": token, "hostname": runtime + "-host", "runtimes": []string{runtime},
			"protocolVersion": "v1", "agentVersion": "my-own-worker/0.1", "capacity": map[string]any{"slots": 1},
		})
		w.credential, _ = reg["credential"].(string)
		if w.credential == "" {
			t.Fatalf("no credential: %v", reg)
		}
		return w
	}
	node := join("node/22")
	python := join("python/3.12")

	// A workflow for the node runtime: the manifest is all the control plane reads.
	h.rest(http.MethodPut, "/api/v1/namespaces/default/workflows/Greet", v1.WorkflowSpec{
		Manifest: json.RawMessage(`{"name":"Greet","entrypoint":"greet.js:Greet","runtime":"node/22",
			"inputs_schema":{"type":"object"},"tasks":{"hello":{}}}`),
		Source: v1.Source{LocalRoot: "/code"},
	}, nil)
	var run v1.Run
	h.rest(http.MethodPost, "/api/v1/namespaces/default/workflows/Greet/runs", v1.StartRunRequest{Inputs: json.RawMessage(`{}`)}, &run)

	// Work goes by runtime: the Python worker is never offered node code.
	if items := python.poll(1); len(items) != 0 {
		t.Fatalf("a python worker received node work: %v", items)
	}

	// Step 1: "replay" the body, which schedules the task hello("flyke").
	step := node.pollOne()
	if _, ok := step["step"]; !ok {
		t.Fatalf("expected a step, got %v", step)
	}
	node.call("Heartbeat", map[string]any{"freeSlots": 0, "activeLeases": []string{step["leaseId"].(string)}})
	node.call("CompleteStep", map[string]any{"leaseId": step["leaseId"], "commands": []any{
		map[string]any{"ref": 1, "scheduleTask": map[string]any{"name": "hello", "args": jsonPayload([]string{"flyke"})}},
	}})

	// The task: ack, run, report the result.
	task := node.pollOne()
	if task["task"].(map[string]any)["name"] != "hello" {
		t.Fatalf("expected task hello, got %v", task)
	}
	if ack := node.call("AckTask", map[string]any{"leaseId": task["leaseId"]}); ack["proceed"] != true {
		t.Fatalf("ack refused: %v", ack)
	}
	node.call("CompleteTask", map[string]any{"leaseId": task["leaseId"], "result": jsonPayload("hello flyke")})

	// Step 2: the history holds the result; complete the run with it.
	step2 := node.pollOne()
	node.call("CompleteStep", map[string]any{"leaseId": step2["leaseId"], "commands": []any{
		map[string]any{"ref": 2, "completeRun": map[string]any{"result": jsonPayload("hello flyke")}},
	}})
	done := h.waitPhase(run.Metadata.Name, "Succeeded")
	if string(done.Status.Result) != `"hello flyke"` {
		t.Fatalf("result %s", done.Status.Result)
	}

	// The control plane lists it like any worker.
	var workers v1.List[v1.Worker]
	h.rest(http.MethodGet, "/api/v1/namespaces/default/workers", nil, &workers)
	found := false
	for _, w := range workers.Items {
		found = found || (len(w.Status.Runtimes) == 1 && w.Status.Runtimes[0] == "node/22" && w.Status.Phase == "Ready")
	}
	if !found {
		t.Fatalf("node worker not listed as Ready: %+v", workers)
	}
	node.call("Deregister", map[string]any{})
}
