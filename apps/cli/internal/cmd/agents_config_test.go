package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/emergent-company/emergent.memory/apps/cli/internal/config"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const agentConfigTestProjectID = "11111111-1111-1111-1111-111111111111"
const agentConfigTestAgentID = "22222222-2222-2222-2222-222222222222"

// agentConfigServer records agent write bodies and serves a stored agent for
// GETs. updateStatus lets a test make PATCH fail the way the server's config
// validation does.
type agentConfigServer struct {
	mu           sync.Mutex
	createBodies []map[string]json.RawMessage
	updateBodies []map[string]json.RawMessage
	getCount     int
	storedConfig map[string]any
	updateStatus int
	updateBody   string
}

func newAgentConfigServer(t *testing.T) (*httptest.Server, *agentConfigServer) {
	t.Helper()
	state := &agentConfigServer{
		storedConfig: map[string]any{
			"concurrency": map[string]any{"maxConcurrentRuns": 2, "onOverlap": "queue"},
		},
	}
	mux := http.NewServeMux()

	writeAgent := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"data": map[string]any{
				"id":        agentConfigTestAgentID,
				"projectId": agentConfigTestProjectID,
				"name":      "queue-drainer",
				"enabled":   true,
				"config":    state.storedConfig,
			},
		})
	}

	mux.HandleFunc("/api/projects/"+agentConfigTestProjectID+"/agents", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("unexpected %s on create route", r.Method)
			http.NotFound(w, r)
			return
		}
		body := decodeBody(t, r)
		state.mu.Lock()
		state.createBodies = append(state.createBodies, body)
		state.mu.Unlock()
		writeAgent(w)
	})

	mux.HandleFunc("/api/projects/"+agentConfigTestProjectID+"/agents/"+agentConfigTestAgentID, func(w http.ResponseWriter, r *http.Request) {
		state.mu.Lock()
		defer state.mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			state.getCount++
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"id":        agentConfigTestAgentID,
					"projectId": agentConfigTestProjectID,
					"name":      "queue-drainer",
					"enabled":   true,
					"config":    state.storedConfig,
				},
			})
		case http.MethodPatch:
			body := decodeBody(t, r)
			state.updateBodies = append(state.updateBodies, body)
			if state.updateStatus >= 400 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(state.updateStatus)
				_, _ = io.WriteString(w, state.updateBody)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"id":        agentConfigTestAgentID,
					"projectId": agentConfigTestProjectID,
					"name":      "queue-drainer",
					"enabled":   true,
					"config":    state.storedConfig,
				},
			})
		default:
			t.Errorf("unexpected %s on agent route", r.Method)
			http.NotFound(w, r)
		}
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, state
}

func decodeBody(t *testing.T, r *http.Request) map[string]json.RawMessage {
	t.Helper()
	defer func() { _ = r.Body.Close() }()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("read request body: %v", err)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode request body: %v (%s)", err, raw)
	}
	return body
}

// newAgentConfigTestCmd wires a --config/--config-file-bearing subcommand under
// a root that owns the global persistent --config (CLI config file), the same
// shadowing shape the real CLI has after issue #1952.
func newAgentConfigTestCmd(t *testing.T, serverURL, use string, runE func(*cobra.Command, []string) error) (*cobra.Command, *bytes.Buffer) {
	t.Helper()

	t.Setenv("HOME", t.TempDir())
	t.Setenv("MEMORY_SERVER_URL", serverURL)
	t.Setenv("MEMORY_PROJECT_ID", agentConfigTestProjectID)
	t.Setenv("MEMORY_PROJECT_TOKEN", "emt_test-project-token-0000")
	t.Setenv("MEMORY_PROJECT_API_KEY", "")
	t.Setenv("MEMORY_API_KEY", "")
	t.Setenv("MEMORY_ACCOUNT_API_KEY", "")
	t.Setenv("MEMORY_PROJECT", "")
	t.Setenv("CI", "1")

	prevServer := viper.GetString("server")
	prevToken := viper.GetString("project_token")
	viper.Set("server", serverURL)
	viper.Set("project_token", "")
	t.Cleanup(func() {
		viper.Set("server", prevServer)
		viper.Set("project_token", prevToken)
	})

	prevProject, prevName := agentProjectID, agentName
	prevConfig, prevConfigFile := agentConfig, agentConfigFile
	agentProjectID, agentName = "", "queue-drainer"
	agentConfig, agentConfigFile = "", ""
	t.Cleanup(func() {
		agentProjectID, agentName = prevProject, prevName
		agentConfig, agentConfigFile = prevConfig, prevConfigFile
	})

	root := &cobra.Command{Use: "memory"}
	root.PersistentFlags().String("config", "", "config file (default is $HOME/.memory/config.yaml)")

	cmd := &cobra.Command{Use: use, RunE: runE}
	cmd.Flags().StringVar(&agentName, "name", agentName, "Agent name")
	registerAgentConfigFlags(cmd)
	root.AddCommand(cmd)

	out := &bytes.Buffer{}
	cmd.SetOut(out)
	cmd.SetErr(out)
	return cmd, out
}

func setAgentFlags(t *testing.T, cmd *cobra.Command, flags map[string]string) {
	t.Helper()
	for name, value := range flags {
		if cmd.Flags().Lookup(name) == nil {
			t.Fatalf("flag --%s is not registered", name)
		}
		if err := cmd.Flags().Set(name, value); err != nil {
			t.Fatalf("set --%s: %v", name, err)
		}
	}
}

const agentConfigTestJSON = `{
  "triggerCondition": {
    "mode": "all",
    "checks": [{"type": "pending_work_min", "params": {"source": "consolidation_pairs", "min": 1}}]
  },
  "concurrency": {"maxConcurrentRuns": 1, "onOverlap": "skip"}
}`

func TestRunCreateAgentSendsConfig(t *testing.T) {
	srv, state := newAgentConfigServer(t)
	cmd, _ := newAgentConfigTestCmd(t, srv.URL, "create", runCreateAgent)
	setAgentFlags(t, cmd, map[string]string{"config": agentConfigTestJSON})

	if err := runCreateAgent(cmd, nil); err != nil {
		t.Fatalf("runCreateAgent: %v", err)
	}

	state.mu.Lock()
	defer state.mu.Unlock()
	if len(state.createBodies) != 1 {
		t.Fatalf("got %d create requests, want 1", len(state.createBodies))
	}
	got := string(state.createBodies[0]["config"])
	assertAgentConfigJSON(t, got)
}

func TestRunCreateAgentReadsConfigFile(t *testing.T) {
	srv, state := newAgentConfigServer(t)
	cmd, _ := newAgentConfigTestCmd(t, srv.URL, "create", runCreateAgent)
	path := filepath.Join(t.TempDir(), "agent-config.json")
	if err := os.WriteFile(path, []byte(agentConfigTestJSON), 0o600); err != nil {
		t.Fatalf("write config file: %v", err)
	}
	setAgentFlags(t, cmd, map[string]string{"config-file": path})

	if err := runCreateAgent(cmd, nil); err != nil {
		t.Fatalf("runCreateAgent: %v", err)
	}

	state.mu.Lock()
	defer state.mu.Unlock()
	if len(state.createBodies) != 1 {
		t.Fatalf("got %d create requests, want 1", len(state.createBodies))
	}
	assertAgentConfigJSON(t, string(state.createBodies[0]["config"]))
}

func TestRunCreateAgentRejectsBadConfigBeforeRequest(t *testing.T) {
	srv, state := newAgentConfigServer(t)

	tests := []struct {
		name  string
		flags map[string]string
		want  string
	}{
		{
			name:  "invalid json",
			flags: map[string]string{"config": `{"triggerCondition":`},
			want:  "invalid --config",
		},
		{
			name:  "top-level array",
			flags: map[string]string{"config": `[{"type":"pending_work_min"}]`},
			want:  "invalid --config",
		},
		{
			name:  "null",
			flags: map[string]string{"config": `null`},
			want:  "--config must be a JSON object",
		},
		{
			name:  "both flags",
			flags: map[string]string{"config": `{}`, "config-file": "/tmp/nope.json"},
			want:  "mutually exclusive",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cmd, _ := newAgentConfigTestCmd(t, srv.URL, "create", runCreateAgent)
			setAgentFlags(t, cmd, tc.flags)
			err := runCreateAgent(cmd, nil)
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want it to contain %q", err, tc.want)
			}
			state.mu.Lock()
			defer state.mu.Unlock()
			if len(state.createBodies) != 0 {
				t.Errorf("a refused config must not reach the API, got %d requests", len(state.createBodies))
			}
		})
	}
}

func TestRunUpdateAgentSendsFullConfig(t *testing.T) {
	srv, state := newAgentConfigServer(t)
	cmd, _ := newAgentConfigTestCmd(t, srv.URL, "update", runUpdateAgent)
	setAgentFlags(t, cmd, map[string]string{"config": agentConfigTestJSON})

	if err := runUpdateAgent(cmd, []string{agentConfigTestAgentID}); err != nil {
		t.Fatalf("runUpdateAgent: %v", err)
	}

	state.mu.Lock()
	defer state.mu.Unlock()
	if len(state.updateBodies) != 1 {
		t.Fatalf("got %d update requests, want 1", len(state.updateBodies))
	}
	raw, ok := state.updateBodies[0]["config"]
	if !ok {
		t.Fatal("PATCH body is missing the config object")
	}
	assertAgentConfigJSON(t, string(raw))
}

func TestRunUpdateAgentShowsStoredConfigWhenServerRejectsConfig(t *testing.T) {
	srv, state := newAgentConfigServer(t)
	state.updateStatus = http.StatusBadRequest
	state.updateBody = `{"error":{"code":"invalid_config","message":"triggerCondition.checks[0].type: unsupported check type"}}`

	cmd, _ := newAgentConfigTestCmd(t, srv.URL, "update", runUpdateAgent)
	setAgentFlags(t, cmd, map[string]string{"config": `{"triggerCondition":{"mode":"all","checks":[{"type":"bogus"}]}}`})

	err := runUpdateAgent(cmd, []string{agentConfigTestAgentID})
	if err == nil {
		t.Fatal("expected an error")
	}
	msg := err.Error()
	for _, want := range []string{
		"unsupported check type", // the server's 400 detail
		"current stored config",  // so the operator can rebuild a replacement
		"maxConcurrentRuns",      // the stored concurrency section
		"replace the whole object",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q missing %q", msg, want)
		}
	}

	state.mu.Lock()
	defer state.mu.Unlock()
	if state.getCount == 0 {
		t.Error("a rejected config update must fetch the stored config for the error message")
	}
}

func TestRunUpdateAgentRejectedWithoutConfigKeepsShortError(t *testing.T) {
	srv, state := newAgentConfigServer(t)
	state.updateStatus = http.StatusBadRequest
	state.updateBody = `{"error":{"message":"cron schedule is invalid"}}`
	cmd, _ := newAgentConfigTestCmd(t, srv.URL, "update", runUpdateAgent)
	setAgentFlags(t, cmd, map[string]string{"name": "renamed"})

	// There is no config to explain; a plain failure must not invent one.
	err := runUpdateAgent(cmd, []string{agentConfigTestAgentID})
	if err == nil {
		t.Fatal("expected an error from the fake server")
	}
	if strings.Contains(err.Error(), "current stored config") {
		t.Errorf("non-config update should not print a config block: %v", err)
	}
}

func TestParseAgentConfig(t *testing.T) {
	t.Run("file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "cfg.json")
		if err := os.WriteFile(path, []byte(`{"concurrency":{"maxConcurrentRuns":1}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := parseAgentConfig("", path)
		if err != nil {
			t.Fatalf("parseAgentConfig: %v", err)
		}
		if cfg["concurrency"] == nil {
			t.Errorf("config = %v, want concurrency", cfg)
		}
	})

	t.Run("empty file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "empty.json")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := parseAgentConfig("", path); err == nil {
			t.Fatal("expected an error for an empty --config-file")
		}
	})

	t.Run("missing file", func(t *testing.T) {
		if _, err := parseAgentConfig("", filepath.Join(t.TempDir(), "missing.json")); err == nil {
			t.Fatal("expected an error for a missing --config-file")
		}
	})

	t.Run("unset", func(t *testing.T) {
		cfg, err := parseAgentConfig("", "")
		if err != nil || cfg != nil {
			t.Fatalf("parseAgentConfig(\"\",\"\") = %v, %v; want nil, nil", cfg, err)
		}
	})
}

func TestRunGetAgentShowsTriggerConditionAndConcurrency(t *testing.T) {
	srv, state := newAgentConfigServer(t)
	state.storedConfig = map[string]any{
		"triggerCondition": map[string]any{
			"mode":   "all",
			"checks": []any{map[string]any{"type": "pending_work_min"}},
		},
		"concurrency": map[string]any{"maxConcurrentRuns": 1, "onOverlap": "skip"},
	}

	cmd, out := newAgentConfigTestCmd(t, srv.URL, "get", runGetAgent)
	if err := runGetAgent(cmd, []string{agentConfigTestAgentID}); err != nil {
		t.Fatalf("runGetAgent: %v", err)
	}

	got := out.String()
	for _, want := range []string{
		"Config:",
		"triggerCondition:",
		"pending_work_min",
		"concurrency:",
		"maxConcurrentRuns",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("get output missing %q:\n%s", want, got)
		}
	}
}

// TestAgentConfigFlagsDoNotShadowGlobalConfigFlag is the end-to-end guard for
// the collision between the global --config (CLI config file) and the local
// --config (agent JSON) added to agents create/update by issue #1952.
//
// It executes a root command with the same shape as the real CLI, passing the
// global config file before the subcommand and the agent JSON after it. The
// client must use the config file (the only source of the test server URL) and
// the request must carry the agent JSON. This only works because
// rootCmd.TraverseChildren parses the global flag at the root; with Cobra's
// default traversal the local flag wins the name collision, the root flag stays
// unset, and the client silently falls back to ambient credentials.
func TestAgentConfigFlagsDoNotShadowGlobalConfigFlag(t *testing.T) {
	if !rootCmd.TraverseChildren {
		t.Fatal("rootCmd.TraverseChildren must stay true so the global --config is parsed before the leaf")
	}

	srv, state := newAgentConfigServer(t)

	t.Setenv("HOME", t.TempDir())
	for _, key := range []string{
		"MEMORY_CONFIG",
		"MEMORY_SERVER_URL",
		"MEMORY_API_KEY",
		"MEMORY_ACCOUNT_API_KEY",
		"MEMORY_PROJECT_API_KEY",
		"MEMORY_PROJECT_TOKEN",
		"MEMORY_PROJECT_ID",
		"MEMORY_PROJECT",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("CI", "1")

	// Only this file knows the test server URL and project, so a request that
	// reaches the fake server proves the global --config was honoured.
	configPath := filepath.Join(t.TempDir(), "tenant.yaml")
	if err := config.Save(&config.Config{
		ServerURL:    srv.URL,
		ProjectID:    agentConfigTestProjectID,
		ProjectToken: "emt_test-project-token-0000",
	}, configPath); err != nil {
		t.Fatalf("write config file: %v", err)
	}

	prevServer := viper.GetString("server")
	prevProject := viper.GetString("project_id")
	prevToken := viper.GetString("project_token")
	viper.Set("server", "")
	viper.Set("project_id", "")
	viper.Set("project_token", "")
	t.Cleanup(func() {
		viper.Set("server", prevServer)
		viper.Set("project_id", prevProject)
		viper.Set("project_token", prevToken)
	})

	prevProjectFlag, prevName := agentProjectID, agentName
	prevConfig, prevConfigFile := agentConfig, agentConfigFile
	agentProjectID, agentName = "", ""
	agentConfig, agentConfigFile = "", ""
	t.Cleanup(func() {
		agentProjectID, agentName = prevProjectFlag, prevName
		agentConfig, agentConfigFile = prevConfig, prevConfigFile
	})

	root := &cobra.Command{Use: "memory", TraverseChildren: true}
	globalConfig := root.PersistentFlags().String("config", "", "config file (default is $HOME/.memory/config.yaml)")
	create := &cobra.Command{Use: "create", RunE: runCreateAgent}
	create.Flags().StringVar(&agentName, "name", "", "Agent name")
	registerAgentConfigFlags(create)
	root.AddCommand(create)

	out := &bytes.Buffer{}
	root.SetOut(out)
	root.SetErr(out)
	root.SetArgs([]string{"--config", configPath, "create", "--name", "queue-drainer", "--config", agentConfigTestJSON})

	if err := root.Execute(); err != nil {
		t.Fatalf("root.Execute: %v\noutput:\n%s", err, out.String())
	}

	if got := *globalConfig; got != configPath {
		t.Errorf("global --config = %q, want %q", got, configPath)
	}
	if got := create.Flags().Lookup("config").Value.String(); got != agentConfigTestJSON {
		t.Errorf("local --config = %q, want the agent JSON", got)
	}

	state.mu.Lock()
	defer state.mu.Unlock()
	if len(state.createBodies) != 1 {
		t.Fatalf("got %d create requests, want 1", len(state.createBodies))
	}
	assertAgentConfigJSON(t, string(state.createBodies[0]["config"]))
}

func assertAgentConfigJSON(t *testing.T, raw string) {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("decode config from request: %v (%s)", err, raw)
	}
	var want map[string]any
	if err := json.Unmarshal([]byte(agentConfigTestJSON), &want); err != nil {
		t.Fatalf("decode expected config: %v", err)
	}
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("config sent = %s, want %s", gotJSON, wantJSON)
	}
}
