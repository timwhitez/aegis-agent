package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aegis-agent/internal/config"
	"aegis-agent/internal/runtime"
	"aegis-agent/internal/session"
	"aegis-agent/internal/webconsole"
)

func TestIssue261CLIAndWebConsoleSharePersistedHandoffAndSubBudgetFacts(t *testing.T) {
	verboseReply := "CLI_WEB_HEAD_" + strings.Repeat("A", 3500) + strings.Repeat("BODY_", 2500) + strings.Repeat("Z", 3500) + "_CLI_WEB_TAIL"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()
		w.Header().Set("Content-Type", "application/json")
		argsJSON, _ := json.Marshal(map[string]string{"message": verboseReply})
		resp := map[string]any{
			"id":     "resp_cli_web",
			"status": "completed",
			"output": []map[string]any{{
				"type":      "function_call",
				"call_id":   "call_fin",
				"name":      "finish",
				"arguments": string(argsJSON),
			}},
			"usage": map[string]int{"input_tokens": 120, "output_tokens": 280},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(server.Close)

	rootDir := t.TempDir()
	sessionsDir := filepath.Join(rootDir, "sessions")
	cfgPath := filepath.Join(rootDir, "config.yaml")
	cfgYAML := strings.Join([]string{
		"schema_version: 1",
		"default_provider: frontier",
		"providers:",
		"  frontier:",
		"    api_provider: openai-compatible",
		"    api_key_env: TEST_AEGIS_261_KEY",
		"    base_url: " + server.URL,
		"    model: m4-coordinator",
		"  worker_fast:",
		"    api_provider: openai-compatible",
		"    api_key_env: TEST_AEGIS_261_KEY",
		"    base_url: " + server.URL,
		"    model: flash-worker-v1",
		"session:",
		"  dir: " + sessionsDir,
		"  dir_mode: \"0700\"",
		"runtime:",
		"  multi_agent:",
		"    enabled: true",
		"    worker_profiles:",
		"      flash:",
		"        provider: worker_fast",
		"        model: flash-worker-v1",
	}, "\n") + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("TEST_AEGIS_261_KEY", "dummy-local-key")

	cfg, _, err := config.LoadWithReport(cfgPath, rootDir)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	store := session.NewStore(sessionsDir)
	parentID := "20261209-140000-parent"
	now := time.Now().UTC()
	parentBudget := session.NewEffectiveBudget("parent.budget", 0, 0, 0, 0, now)
	_ = session.ApplyChildSubBudget(parentBudget, session.ChildSubBudget{MaxTokens: 20000, MaxRequests: 10, LeaseTTLSec: 300}, 0, now)
	parentMeta := session.SessionMetadata{
		SchemaVersion:    1,
		ID:               parentID,
		CreatedAt:        now.Format(time.RFC3339Nano),
		Workdir:          rootDir,
		Mode:             session.ModeRun,
		Provider:         "frontier",
		Model:            "m4-coordinator",
		CompletionPolicy: session.CompletionPolicyInteractive,
		EffectiveBudget:  parentBudget,
	}
	if err := store.Create(parentMeta, session.State{Status: session.StatusAwaitingInput, Phase: "turn_decide", UpdatedAt: parentMeta.CreatedAt}); err != nil {
		t.Fatalf("create parent: %v", err)
	}

	// 1. Run CLI `experimental delegate` with --worker-profile and sub-budget flags.
	var delOut, delErr bytes.Buffer
	err = Run(context.Background(), []string{
		"experimental", "delegate", parentID, "Audit subsystem",
		"--config", cfgPath,
		"--worker-profile", "flash",
		"--max-tokens", "5000",
		"--max-requests", "3",
		"--lease-ttl", "60s",
		"--isolation", "off",
		"--json",
	}, &delOut, &delErr)
	if err != nil {
		t.Fatalf("CLI delegate failed: %v stderr=%s", err, delErr.String())
	}
	var cliDel runtime.DelegateResult
	if err := json.Unmarshal(delOut.Bytes(), &cliDel); err != nil {
		t.Fatalf("decode CLI delegate json: %v out=%s", err, delOut.String())
	}
	if cliDel.SessionID == "" || cliDel.TaskReport == nil || cliDel.EffectiveBudget == nil {
		t.Fatalf("expected task_report and effective_budget in CLI delegate output, got %#v", cliDel)
	}

	// 2. Run CLI `experimental children --json` and verify persisted facts.
	var childOut, childErr bytes.Buffer
	if err := Run(context.Background(), []string{"experimental", "children", parentID, "--config", cfgPath, "--json"}, &childOut, &childErr); err != nil {
		t.Fatalf("CLI children failed: %v stderr=%s", err, childErr.String())
	}
	var cliChildren runtime.ChildrenResult
	if err := json.Unmarshal(childOut.Bytes(), &cliChildren); err != nil {
		t.Fatalf("decode CLI children json: %v", err)
	}
	if len(cliChildren.Sessions) != 1 {
		t.Fatalf("expected 1 child session in CLI children, got %d", len(cliChildren.Sessions))
	}
	cliSummary := cliChildren.Sessions[0]

	// 3. Query Web Console GET /api/sessions/<child-id> and GET /api/sessions/<parent-id>.
	svc, err := webconsole.New(cfg, webconsole.Options{WorkerCount: 0})
	if err != nil {
		t.Fatalf("webconsole.New: %v", err)
	}
	t.Cleanup(svc.Close)

	getDetail := func(id string) webconsole.SessionDetailResponse {
		req := httptest.NewRequest(http.MethodGet, "/api/sessions/"+id, nil)
		req.Host = "127.0.0.1"
		w := httptest.NewRecorder()
		svc.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET /api/sessions/%s: %d %s", id, w.Code, w.Body.String())
		}
		var detail webconsole.SessionDetailResponse
		if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil {
			t.Fatalf("decode web detail: %v", err)
		}
		return detail
	}

	webChild := getDetail(cliDel.SessionID)
	webParent := getDetail(parentID)

	// Verify CLI and Web Console expose identical persisted handoff and sub-budget facts from disk.
	if webChild.TaskReport == nil || cliSummary.TaskReport == nil {
		t.Fatalf("missing task_report on web (%#v) or cli (%#v)", webChild.TaskReport, cliSummary.TaskReport)
	}
	if webChild.TaskReport.TaskID != cliSummary.TaskReport.TaskID ||
		webChild.TaskReport.ReplyTruncated != true ||
		webChild.TaskReport.TranscriptPointer != cliSummary.TaskReport.TranscriptPointer {
		t.Fatalf("handoff mismatch between Web and CLI: web=%#v cli=%#v", webChild.TaskReport, cliSummary.TaskReport)
	}
	if webChild.Metadata.EffectiveBudget == nil || cliSummary.EffectiveBudget == nil {
		t.Fatalf("missing effective_budget on web or cli")
	}
	if webChild.Metadata.EffectiveBudget.MaxTokens != 5000 ||
		cliSummary.EffectiveBudget.MaxTokens != 5000 ||
		webChild.Metadata.EffectiveBudget.UsedTokens != 400 ||
		cliSummary.EffectiveBudget.UsedTokens != 400 ||
		webChild.Metadata.EffectiveBudget.MaxRequests != 3 ||
		webChild.Metadata.Model != "flash-worker-v1" {
		t.Fatalf("sub-budget / worker model parity mismatch: webMeta=%#v cliSummary=%#v", webChild.Metadata, cliSummary)
	}
	if len(webParent.Children.Sessions) != 1 || webParent.Children.Sessions[0].TaskReport == nil {
		t.Fatalf("expected parent Web detail children to include persisted task_report: %#v", webParent.Children.Sessions)
	}
}
