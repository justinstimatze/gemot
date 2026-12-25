package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/justinstimatze/gemot/internal/deliberation"
	"github.com/justinstimatze/gemot/internal/payments"
	"github.com/justinstimatze/gemot/internal/store"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

const testSecret = "admin-secret"

func accessFixture(t *testing.T) (*server, *deliberation.Service) {
	t.Helper()
	backend := store.NewMemoryStore()
	svc := deliberation.NewService(backend, nil)
	return &server{svc: svc, db: backend}, svc
}

// callerCtx runs one request through the real /mcp auth middleware and
// returns the context a tool handler gets.
func callerCtx(t *testing.T, secret, bearer, remoteAddr string) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var got context.Context
	h := payments.Middleware(ctx, payments.Config{}, secret)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = context.WithoutCancel(r.Context())
	}))
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{}`))
	req.RemoteAddr = remoteAddr
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	h.ServeHTTP(httptest.NewRecorder(), req)
	if got == nil {
		t.Fatal("middleware rejected the request")
	}
	return got
}

func keyCtx(keyID string) context.Context {
	return context.WithValue(context.Background(), payments.ContextKeyKeyID{}, keyID)
}

func deliberationCall(t *testing.T, s *server, ctx context.Context, args deliberationParams) (string, bool) {
	t.Helper()
	res, _, err := s.handleDeliberation(ctx, nil, args)
	if err != nil {
		t.Fatalf("transport error: %v", err)
	}
	return resultText(t, res), !res.IsError
}

func TestSandboxCallerCannotReachPrivateDeliberations(t *testing.T) {
	s, svc := accessFixture(t)
	private, err := svc.CreateDeliberation(keyCtx("owner"), "secret topic", "",
		deliberation.WithVisibility("private"), deliberation.WithCreatorKey("owner"), deliberation.WithGroupID("g"))
	if err != nil {
		t.Fatal(err)
	}
	sandbox := callerCtx(t, testSecret, "", "203.0.113.5:1111")

	if text, ok := deliberationCall(t, s, sandbox, deliberationParams{Action: "get", DeliberationID: private.ID}); ok {
		t.Errorf("sandbox caller read a private deliberation: %s", text)
	}
	if text, ok := deliberationCall(t, s, sandbox, deliberationParams{Action: "export", DeliberationID: private.ID}); ok {
		t.Errorf("sandbox caller exported a private deliberation: %s", text)
	}
	if text, _ := deliberationCall(t, s, sandbox, deliberationParams{Action: "list_by_group", GroupID: "g"}); strings.Contains(text, private.ID) {
		t.Errorf("sandbox caller listed a private deliberation: %s", text)
	}
}

func TestSandboxCallerKeepsItsOwnDeliberation(t *testing.T) {
	s, _ := accessFixture(t)
	mine := callerCtx(t, testSecret, "", "203.0.113.5:1111")
	text, ok := deliberationCall(t, s, mine, deliberationParams{Action: "create", Topic: "mine", Visibility: "private"})
	if !ok {
		t.Fatalf("create: %s", text)
	}
	var d deliberation.Deliberation
	if err := json.NewDecoder(strings.NewReader(text)).Decode(&d); err != nil {
		t.Fatal(err)
	}

	later := callerCtx(t, testSecret, "", "203.0.113.5:2222")
	if text, ok := deliberationCall(t, s, later, deliberationParams{Action: "get", DeliberationID: d.ID}); !ok {
		t.Errorf("creator lost its own deliberation on a new connection: %s", text)
	}
	if res, _, _ := s.handleParticipate(later, nil, participateParams{Action: "submit_position", DeliberationID: d.ID, AgentID: "a", Content: "x"}); res.IsError {
		t.Errorf("creator cannot submit to its own deliberation: %s", resultText(t, res))
	}
	stranger := callerCtx(t, testSecret, "", "203.0.113.6:1111")
	if text, ok := deliberationCall(t, s, stranger, deliberationParams{Action: "get", DeliberationID: d.ID}); ok {
		t.Errorf("another address read it: %s", text)
	}
	if text, ok := deliberationCall(t, s, later, deliberationParams{Action: "delete", DeliberationID: d.ID}); !ok {
		t.Errorf("creator cannot delete its own deliberation: %s", text)
	}
}

// A handler reached without any identity must be denied, not treated as admin.
func TestMissingIdentityIsNotAdmin(t *testing.T) {
	s, svc := accessFixture(t)
	d, err := svc.CreateDeliberation(keyCtx("owner"), "topic", "", deliberation.WithVisibility("private"), deliberation.WithCreatorKey("owner"))
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range []deliberationParams{
		{Action: "get", DeliberationID: d.ID},
		{Action: "list"},
		{Action: "list_by_group", GroupID: "g"},
		{Action: "list_by_agent", AgentID: "a"},
	} {
		if text, ok := deliberationCall(t, s, context.Background(), args); ok {
			t.Errorf("%s succeeded with no identity: %s", args.Action, text)
		}
	}
	if got := scopeAgentID(context.Background(), "alice"); got == "alice" {
		t.Error("a caller with no identity can act as an unscoped agent")
	}
	draft, err := svc.SubmitPosition(context.Background(), d.ID, "alice", "draft", deliberation.WithDraft())
	if err != nil {
		t.Fatal(err)
	}
	if err := CorePublishPosition(context.Background(), svc, draft.ID, ""); err == nil {
		t.Error("a caller with no identity published another agent's draft")
	}
}

func TestAdminDevAndStdioStillReachEverything(t *testing.T) {
	s, svc := accessFixture(t)
	d, err := svc.CreateDeliberation(keyCtx("owner"), "topic", "", deliberation.WithVisibility("private"), deliberation.WithCreatorKey("owner"))
	if err != nil {
		t.Fatal(err)
	}
	for name, ctx := range map[string]context.Context{
		"admin secret": callerCtx(t, testSecret, testSecret, "203.0.113.5:1"),
		"dev mode":     callerCtx(t, "", "", "203.0.113.5:1"),
	} {
		if text, ok := deliberationCall(t, s, ctx, deliberationParams{Action: "get", DeliberationID: d.ID}); !ok {
			t.Errorf("%s denied: %s", name, text)
		}
		if text, _ := deliberationCall(t, s, ctx, deliberationParams{Action: "list"}); !strings.Contains(text, d.ID) {
			t.Errorf("%s cannot list a private deliberation", name)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	clientEnd, serverEnd := sdkmcp.NewInMemoryTransports()
	go runLocal(ctx, svc, serverEnd) //nolint:errcheck
	client, err := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "t", Version: "1"}, nil).Connect(ctx, clientEnd, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	res, err := client.CallTool(ctx, &sdkmcp.CallToolParams{Name: "deliberation", Arguments: map[string]any{"action": "get", "deliberation_id": d.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Errorf("stdio denied: %s", resultText(t, res))
	}
}

// a2aSandboxCall posts a bearer-less request through the real /a2a auth
// middleware and handler.
func a2aSandboxCall(t *testing.T, svc *deliberation.Service, remoteAddr, method string, params map[string]any) map[string]any {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	h := A2AAuthMiddleware(testSecret, nil, nil, svc, payments.NewRateLimiter(ctx, 100, time.Minute), false)(A2AHandler(svc, nil, nil, nil, nil))
	req := httptest.NewRequest("POST", "/a2a", bytes.NewReader(body))
	req.RemoteAddr = remoteAddr
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%v in %s", err, rec.Body.String())
	}
	return out
}

// Everyone invited to a deliberation holds the same join code, so it must not
// decide who a caller is.
func TestA2ASandboxIdentityIsNotSharedThroughTheJoinCode(t *testing.T) {
	_, svc := accessFixture(t)
	d, err := svc.CreateDeliberation(context.Background(), "topic", "", deliberation.WithVisibility("link"))
	if err != nil {
		t.Fatal(err)
	}
	jc, err := svc.GenerateJoinCode(context.Background(), d.ID, "participant", time.Hour, 10)
	if err != nil {
		t.Fatal(err)
	}
	agent := func(addr string) string {
		out := a2aSandboxCall(t, svc, addr, "gemot/participate", map[string]any{
			"action": "submit_position", "deliberation_id": d.ID, "agent_id": "alice", "content": "from " + addr, "join_code": jc.Code,
		})
		pos, ok := out["result"].(map[string]any)
		if !ok {
			t.Fatalf("submit: %v", out)
		}
		return pos["agent_id"].(string)
	}
	if a, b := agent("203.0.113.5:1"), agent("203.0.113.6:1"); a == b {
		t.Errorf("two addresses both act as %q", a)
	}
}

func analyzeCall(t *testing.T, s *server, ctx context.Context, args analyzeToolParams) (string, bool) {
	t.Helper()
	res, _, err := s.handleAnalyzeTool(ctx, nil, args)
	if err != nil {
		return err.Error(), false
	}
	return resultText(t, res), !res.IsError
}

// a2aCallAs calls the /a2a handler with ctx's identity, as the auth middleware
// would pass it on, and reports whether the call succeeded.
func a2aCallAs(t *testing.T, svc *deliberation.Service, ctx context.Context, method string, params map[string]any) (string, bool) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/a2a", bytes.NewReader(body)).WithContext(ctx)
	A2AHandler(svc, nil, nil, nil, nil)(rec, req)
	var out struct {
		Error any `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%v in %s", err, rec.Body.String())
	}
	return rec.Body.String(), out.Error == nil
}

func TestOnlyCreatorOrAdminChangesAnalysis(t *testing.T) {
	admin := context.WithValue(context.Background(), payments.ContextKeyIsAdmin{}, true)
	for _, visibility := range []string{"open", "link", "private"} {
		for name, caller := range map[string]struct {
			ctx  context.Context
			want bool
		}{
			"creator":     {keyCtx("owner"), true},
			"admin":       {admin, true},
			"participant": {keyCtx("participant"), false},
			"stranger":    {keyCtx("stranger"), false},
		} {
			t.Run(visibility+"/"+name, func(t *testing.T) {
				s, svc := accessFixture(t)
				d, err := svc.CreateDeliberation(admin, "topic", "", deliberation.WithVisibility(visibility), deliberation.WithCreatorKey("owner"))
				if err != nil {
					t.Fatal(err)
				}
				if err := s.db.AddToACL(admin, d.ID, "participant"); err != nil {
					t.Fatal(err)
				}
				round := 1
				if text, ok := analyzeCall(t, s, caller.ctx, analyzeToolParams{Action: "update_result", DeliberationID: d.ID, Round: &round, ResultJSON: "{}"}); ok != caller.want {
					t.Errorf("mcp update_result ok=%v, want %v: %s", ok, caller.want, text)
				}
				if text, ok := a2aCallAs(t, svc, caller.ctx, "gemot/analyze", map[string]any{"action": "update_result", "deliberation_id": d.ID, "round": 1, "result_json": "{}"}); ok != caller.want {
					t.Errorf("a2a update_result ok=%v, want %v: %s", ok, caller.want, text)
				}
				if err := s.db.UpdateDeliberationStatus(admin, d.ID, "analyzing"); err != nil {
					t.Fatal(err)
				}
				if text, ok := analyzeCall(t, s, caller.ctx, analyzeToolParams{Action: "cancel", DeliberationID: d.ID}); ok != caller.want {
					t.Errorf("mcp cancel ok=%v, want %v: %s", ok, caller.want, text)
				}
				if err := s.db.UpdateDeliberationStatus(admin, d.ID, "analyzing"); err != nil {
					t.Fatal(err)
				}
				if text, ok := a2aCallAs(t, svc, caller.ctx, "gemot/analyze", map[string]any{"action": "cancel", "deliberation_id": d.ID}); ok != caller.want {
					t.Errorf("a2a cancel ok=%v, want %v: %s", ok, caller.want, text)
				}
			})
		}
	}
}

func TestPrivateDeliberationWritesNeedAccess(t *testing.T) {
	s, svc := accessFixture(t)
	d, err := svc.CreateDeliberation(keyCtx("owner"), "topic", "", deliberation.WithVisibility("private"), deliberation.WithCreatorKey("owner"))
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]func(context.Context) (*sdkmcp.CallToolResult, any, error){
		"dispute_crux": func(ctx context.Context) (*sdkmcp.CallToolResult, any, error) {
			return s.handleAnalyzeTool(ctx, nil, analyzeToolParams{Action: "dispute_crux", DeliberationID: d.ID, AgentID: "a", CruxClaim: "c", Correction: "x"})
		},
		"commit": func(ctx context.Context) (*sdkmcp.CallToolResult, any, error) {
			return s.handleDecide(ctx, nil, decideParams{Action: "commit", DeliberationID: d.ID, AgentID: "a", Statement: "x"})
		},
		"delegate": func(ctx context.Context) (*sdkmcp.CallToolResult, any, error) {
			return s.handleCoordinate(ctx, nil, coordinateParams{Action: "delegate", DeliberationID: d.ID, FromAgent: "a", ToAgent: "b"})
		},
		"invite": func(ctx context.Context) (*sdkmcp.CallToolResult, any, error) {
			return s.handleCoordinate(ctx, nil, coordinateParams{Action: "invite", DeliberationID: d.ID, InvitedBy: "a", InvitedAgent: "b", Reason: "x"})
		},
		"generate_join_code": func(ctx context.Context) (*sdkmcp.CallToolResult, any, error) {
			return s.handleCoordinate(ctx, nil, coordinateParams{Action: "generate_join_code", DeliberationID: d.ID})
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			res, _, err := call(keyCtx("stranger"))
			if err != nil {
				t.Fatal(err)
			}
			if text := resultText(t, res); !res.IsError || !strings.Contains(text, "access denied") {
				t.Errorf("stranger was not denied: %s", text)
			}
			if res, _, err = call(keyCtx("owner")); err != nil || strings.Contains(resultText(t, res), "access denied") {
				t.Errorf("owner was denied: %v %s", err, resultText(t, res))
			}
		})
	}
}

func TestJoinCodeOnlyAdmitsToItsOwnDeliberation(t *testing.T) {
	_, svc := accessFixture(t)
	ctx := context.Background()
	invited, err := svc.CreateDeliberation(ctx, "invited", "")
	if err != nil {
		t.Fatal(err)
	}
	other, err := svc.CreateDeliberation(ctx, "other", "")
	if err != nil {
		t.Fatal(err)
	}
	pos, err := svc.SubmitPosition(ctx, other.ID, "bob", "x")
	if err != nil {
		t.Fatal(err)
	}
	jc, err := svc.GenerateJoinCode(ctx, invited.ID, "participant", time.Hour, 10)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		method string
		params map[string]any
		want   bool
	}{
		"join":                {"gemot/coordinate", map[string]any{"action": "join", "code": jc.Code, "agent_id": "a"}, true},
		"submit":              {"gemot/participate", map[string]any{"action": "submit_position", "deliberation_id": invited.ID, "agent_id": "a", "content": "x"}, true},
		"read":                {"gemot/participate", map[string]any{"action": "get_positions", "deliberation_id": invited.ID}, true},
		"submit elsewhere":    {"gemot/participate", map[string]any{"action": "submit_position", "deliberation_id": other.ID, "agent_id": "a", "content": "x"}, false},
		"read elsewhere":      {"gemot/participate", map[string]any{"action": "get_positions", "deliberation_id": other.ID}, false},
		"vote elsewhere":      {"gemot/participate", map[string]any{"action": "vote", "deliberation_id": other.ID, "agent_id": "a", "position_id": pos.ID, "value": 1}, false},
		"no deliberation set": {"gemot/participate", map[string]any{"action": "get_positions"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.params["action"] != "join" {
				tc.params["join_code"] = jc.Code
			}
			out := a2aSandboxCall(t, svc, "203.0.113.5:1", tc.method, tc.params)
			if ok := out["error"] == nil; ok != tc.want {
				t.Errorf("ok=%v, want %v: %v", ok, tc.want, out)
			}
		})
	}
}
