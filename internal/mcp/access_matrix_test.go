package mcp

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/justinstimatze/gemot/internal/deliberation"
	"github.com/justinstimatze/gemot/internal/payments"
	"github.com/justinstimatze/gemot/internal/principal"
	"github.com/justinstimatze/gemot/internal/store"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// The access matrix: who may do what to a private deliberation. Each row runs
// as six callers through the routes and middleware the server really uses.
//
// Adding an action or a route without a row here fails
// TestAccessMatrixListsEverything, so decide its access when you add it.

// Columns of an expectation, in order. "Y" is allowed, "-" is refused.
var matrixCallers = []string{
	"no key",   // sends no credentials
	"sandbox",  // no key, but holds a join code for the deliberation
	"stranger", // valid key, no access
	"invited",  // valid key on the ACL, with a position of its own
	"creator",  // the key that created the deliberation
	"admin",    // the admin secret
}

const (
	members     = "---YYY" // everyone who can read a private deliberation
	owner       = "----YY"
	adminOnly   = "-----Y"
	anyone      = "YYYYYY" // touches no private deliberation, or only the caller's own things
	anyKey      = "--YYYY" // the same on /a2a, which needs a key
	codeHolders = "-YYYYY" // the code is the credential; every caller but "no key" sends it
	absent      = ""       // the transport does not have this action
)

type args = map[string]any

type actionRow struct {
	tool, action string
	mcp, a2a     string
	args         func(f *matrixFixture) args
	// sees marks actions that answer everyone but filter what they return.
	// Allowed then means that the private deliberation is in the response.
	sees bool
	// stopsAt is an error that comes after the access decision, for actions
	// that the fixture does not carry through. It counts as allowed.
	stopsAt string
}

func delib(f *matrixFixture) args   { return args{"deliberation_id": f.delib} }
func asAgent(f *matrixFixture) args { return args{"deliberation_id": f.delib, "agent_id": "me"} }
func none(*matrixFixture) args      { return args{} }

var actionMatrix = []actionRow{
	{tool: "deliberation", action: "create", mcp: anyone, a2a: anyKey, args: func(*matrixFixture) args { return args{"topic": "t"} }},
	{tool: "deliberation", action: "get", mcp: members, a2a: members, args: delib},
	{tool: "deliberation", action: "list", mcp: members, a2a: members, args: none, sees: true},
	{tool: "deliberation", action: "list_by_group", mcp: members, a2a: members, sees: true, args: func(f *matrixFixture) args { return args{"group_id": f.group} }},
	{tool: "deliberation", action: "list_by_agent", mcp: members, a2a: members, sees: true, args: func(f *matrixFixture) args { return args{"agent_id": f.creatorAgent} }},
	{tool: "deliberation", action: "delete", mcp: owner, a2a: owner, args: delib},
	{tool: "deliberation", action: "set_template", mcp: owner, a2a: owner, args: func(f *matrixFixture) args { return args{"deliberation_id": f.delib, "template": "jury"} }},
	// With no creator there is no owner, but private still means private.
	{tool: "deliberation", action: "set_template", mcp: adminOnly, a2a: adminOnly, args: func(f *matrixFixture) args {
		d, err := f.svc.CreateDeliberation(f.ctx, secret, "", deliberation.WithVisibility("private"))
		f.must(err)
		f.delib = d.ID
		return args{"deliberation_id": d.ID, "template": "jury"}
	}},
	{tool: "deliberation", action: "export", mcp: members, a2a: members, args: delib},
	{tool: "deliberation", action: "set_group", mcp: absent, a2a: adminOnly, args: func(f *matrixFixture) args { return args{"deliberation_id": f.delib, "group_id": "other"} }},
	{tool: "deliberation", action: "create_share", mcp: absent, a2a: adminOnly, args: func(f *matrixFixture) args { return args{"group_id": f.group} }},
	{tool: "deliberation", action: "lookup_share", mcp: absent, a2a: members, sees: true, args: func(f *matrixFixture) args { return args{"token": f.shareToken} }},

	{tool: "participate", action: "submit_position", mcp: members, a2a: members, stopsAt: "call get_context before", args: func(f *matrixFixture) args {
		return args{"deliberation_id": f.delib, "agent_id": "me", "content": "x"}
	}},
	{tool: "participate", action: "publish_position", mcp: owner, a2a: owner, args: func(f *matrixFixture) args { return args{"position_id": f.creatorDraft} }},
	{tool: "participate", action: "vote", mcp: members, a2a: members, args: func(f *matrixFixture) args {
		return args{"deliberation_id": f.delib, "agent_id": "me", "position_id": f.position, "value": 1}
	}},
	{tool: "participate", action: "get_positions", mcp: members, a2a: members, args: delib},
	{tool: "participate", action: "get_context", mcp: members, a2a: members, args: asAgent},
	{tool: "participate", action: "withdraw", mcp: members, a2a: members, args: asAgent, stopsAt: "has not participated"},
	{tool: "participate", action: "register_key", mcp: anyone, a2a: anyKey, args: func(*matrixFixture) args {
		return args{"agent_id": "me", "public_key": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}
	}},
	{tool: "participate", action: "revoke_key", mcp: anyone, a2a: anyKey, args: func(*matrixFixture) args { return args{"agent_id": "me"} }},

	{tool: "analyze", action: "run", mcp: members, a2a: members, args: delib},
	{tool: "analyze", action: "get_result", mcp: members, a2a: members, args: delib},
	{tool: "analyze", action: "update_result", mcp: owner, a2a: owner, args: func(f *matrixFixture) args {
		return args{"deliberation_id": f.delib, "round": 1, "result_json": "{}"}
	}},
	{tool: "analyze", action: "cancel", mcp: owner, a2a: owner, args: func(f *matrixFixture) args {
		f.must(f.db.UpdateDeliberationStatus(f.ctx, f.delib, "analyzing"))
		return delib(f)
	}},
	{tool: "analyze", action: "propose_compromise", mcp: members, a2a: members, args: delib, stopsAt: "nothing to compromise on"},
	{tool: "analyze", action: "reframe", mcp: members, a2a: members, args: func(f *matrixFixture) args { return args{"deliberation_id": f.delib, "position_id": f.position} }},
	// Access to one deliberation gives no access to a position in another.
	{tool: "analyze", action: "reframe", mcp: "------", a2a: "------", args: func(f *matrixFixture) args {
		return args{"deliberation_id": f.openDelib, "position_id": f.position}
	}},
	{tool: "analyze", action: "challenge", mcp: members, a2a: members, args: func(f *matrixFixture) args {
		return args{"deliberation_id": f.delib, "agent_id": "me", "reason": "x"}
	}},
	{tool: "analyze", action: "dispute_crux", mcp: members, a2a: members, args: func(f *matrixFixture) args {
		return args{"deliberation_id": f.delib, "agent_id": "me", "crux_claim": "c", "correction": "x"}
	}},
	{tool: "analyze", action: "expert_panel", mcp: anyone, a2a: anyKey, args: func(*matrixFixture) args { return args{"document": "x"} }},
	{tool: "analyze", action: "follow_up", mcp: members, a2a: members, args: delib, stopsAt: "no follow-up positions submitted"},

	{tool: "decide", action: "commit", mcp: members, a2a: members, args: func(f *matrixFixture) args {
		return args{"deliberation_id": f.delib, "agent_id": "me", "statement": "x"}
	}},
	{tool: "decide", action: "get_commitments", mcp: members, a2a: members, args: delib},
	{tool: "decide", action: "fulfill", mcp: members, a2a: members, args: func(f *matrixFixture) args { return args{"commitment_id": f.commitment} }},
	{tool: "decide", action: "break", mcp: members, a2a: members, args: func(f *matrixFixture) args { return args{"commitment_id": f.commitment, "reason": "x"} }},
	// Counts of kept and broken commitments, which are public on purpose.
	{tool: "decide", action: "reputation", mcp: anyone, a2a: anyKey, args: func(f *matrixFixture) args { return args{"agent_id": f.creatorAgent} }},
	{tool: "decide", action: "record_access", mcp: members, a2a: members, args: func(f *matrixFixture) args { return args{"commitment_id": f.commitment, "agent_id": "me"} }},
	{tool: "decide", action: "get_signals", mcp: members, a2a: members, args: func(f *matrixFixture) args { return args{"commitment_id": f.commitment} }},

	{tool: "coordinate", action: "delegate", mcp: members, a2a: members, args: func(f *matrixFixture) args {
		return args{"deliberation_id": f.delib, "from_agent": "me", "to_agent": "you"}
	}},
	{tool: "coordinate", action: "invite", mcp: members, a2a: members, args: func(f *matrixFixture) args {
		return args{"deliberation_id": f.delib, "invited_by": "me", "invited_agent": "you", "reason": "x"}
	}},
	{tool: "coordinate", action: "generate_join_code", mcp: members, a2a: members, args: delib},
	{tool: "coordinate", action: "join", mcp: codeHolders, a2a: codeHolders, args: func(f *matrixFixture) args { return args{"code": f.joinCode(), "agent_id": "me"} }},

	{tool: "admin", action: "report_abuse", mcp: anyone, a2a: anyKey, args: func(f *matrixFixture) args { return args{"deliberation_id": f.delib, "reason": "x"} }},
	{tool: "admin", action: "get_audit_log", mcp: members, a2a: members, args: delib},
	{tool: "admin", action: "list_templates", mcp: anyone, a2a: anyKey, args: none},
	{tool: "admin", action: "get_votes", mcp: members, a2a: members, args: delib},
	{tool: "admin", action: "get_vote_state", mcp: members, a2a: members, args: asAgent},
	{tool: "admin", action: "replica_pubkey", mcp: anyone, a2a: anyKey, args: none},

	// No payment gate here; account_test.go checks that buying needs a key.
	{tool: "account", action: "buy_credits", mcp: anyone, a2a: anyKey, args: none, stopsAt: "buy_credits is not configured"},

	{tool: "agent/info", mcp: absent, a2a: anyKey, args: none},
}

type routeRow struct {
	pattern string
	want    string
	path    func(f *matrixFixture) string
	stream  bool // an SSE stream: allowed means an event for the deliberation arrives
}

var routeMatrix = []routeRow{
	{pattern: "GET /events", want: "-Y-YYY", stream: true, path: func(f *matrixFixture) string {
		if f.caller == "sandbox" {
			return "/events?join_code=" + f.joinCode()
		}
		return "/events?deliberation_id=" + f.delib
	}},
	{pattern: "GET /events", want: members, stream: true, path: func(*matrixFixture) string { return "/events" }},
	{pattern: "/export", want: members, path: func(f *matrixFixture) string { return "/export?deliberation_id=" + f.delib }},
	{pattern: "/join/", want: codeHolders, path: func(f *matrixFixture) string { return "/join/" + f.joinCode() }},
	{pattern: "/try/", want: codeHolders, path: func(f *matrixFixture) string { return "/try/" + f.joinCode() }},
	{pattern: "GET /metrics", want: adminOnly, path: func(*matrixFixture) string { return "/metrics" }},
	{pattern: "/balance", want: "--YYY-", path: func(*matrixFixture) string { return "/balance" }},
}

// Routes that carry every /mcp tool or /a2a method. actionMatrix covers /mcp
// and POST /a2a; the others serve the same tools, so one action checks that
// they identify the caller.
var toolRoutes = []string{"/mcp", "/mcp/", "/mcp/sse", "/mcp/sse/", "POST /a2a"}

// Routes that return no deliberation's data.
var publicRoutes = []string{
	"/", "/.well-known/agent-card.json", "/.well-known/mcp.json", "/.well-known/oauth-authorization-server",
	"/.well-known/oauth-protected-resource", "/about", "/contact", "/content-policy", "/docs", "/docs.md", "/health",
	"/index.md", "/llms.txt", "/og-image.png", "/openapi.json", "/pricing", "/privacy", "/robots.txt", "/sitemap.xml", "/terms",
	"/try", // creates a new sandbox deliberation
	// Payments and OAuth act on keys, not deliberations, and have their own tests.
	"/checkout", "/checkout/success", "/checkout/cancel", "POST /webhook/stripe",
	"POST /oauth/token", "GET /oauth/authorize", "POST /oauth/authorize",
	// 405 responses for the wrong method.
	"/a2a", "/events", "/metrics", "/webhook/stripe", "/oauth/token", "/oauth/authorize",
}

// matrixFixture is one caller facing one fresh private deliberation.
type matrixFixture struct {
	t       *testing.T
	ctx     context.Context // admin
	db      *store.DB
	svc     *deliberation.Service
	credits *payments.CreditStore
	keys    map[string]string // caller → bearer token

	caller       string
	group        string
	delib        string
	openDelib    string
	creatorAgent string
	position     string // by the creator
	creatorDraft string
	commitment   string // by an agent that is none of the callers
	shareToken   string
	code         string
}

// secret is in every text of the private deliberation, so a refused response
// that contains it is a leak.
const secret = "matrix-private-text"

func (f *matrixFixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *matrixFixture) joinCode() string {
	if f.caller == "no key" {
		return "not-a-code"
	}
	return f.code
}

type stubLLM struct{}

func (stubLLM) Analyze(context.Context, []deliberation.Position, []deliberation.Vote, []string) (*deliberation.AnalysisResult, error) {
	return &deliberation.AnalysisResult{}, nil
}

func (stubLLM) GenerateCompromise(context.Context, string, *deliberation.AnalysisResult) (string, error) {
	return secret, nil
}

func (stubLLM) Reframe(_ context.Context, position, _, _ string) (string, error) {
	return position, nil
}

func newMatrixFixture(t *testing.T) *matrixFixture {
	t.Helper()
	t.Setenv("GEMOT_API_SECRET", testSecret)
	t.Setenv("GEMOT_NONCE_STORE", "memory")
	for _, unset := range []string{"GEMOT_REQUIRE_AUTH", "GEMOT_ENVELOPE_MODE", "STRIPE_SECRET_KEY", "GEMOT_ATXP_MERCHANT_ID"} {
		t.Setenv(unset, "")
	}
	db := oauthE2EDB(t)
	svc := deliberation.NewService(db, stubLLM{})
	svc.SetCompromiseGenerator(stubLLM{})
	svc.SetReframer(stubLLM{})
	t.Cleanup(func() { svc.DrainAnalyses(10 * time.Second) })
	f := &matrixFixture{t: t, ctx: deliberation.WithAdmin(context.Background()), db: db, svc: svc, keys: map[string]string{"admin": testSecret}}
	var err error
	f.credits, err = payments.NewCreditStore(db.RawDB())
	f.must(err)
	for _, name := range []string{"stranger", "invited", "creator"} {
		f.keys[name], err = f.credits.GenerateKey(name, "", "", 100000)
		f.must(err)
	}
	return f
}

// as returns a copy of f for one cell: caller, and a new private deliberation.
func (f matrixFixture) as(t *testing.T, caller string) *matrixFixture {
	t.Helper()
	f.t, f.caller = t, caller
	creator, invited := payments.KeyID(f.keys["creator"]), payments.KeyID(f.keys["invited"])
	f.group = "group-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	f.creatorAgent = creator + ":alice"

	d, err := f.svc.CreateDeliberation(f.ctx, secret, secret,
		deliberation.WithVisibility("private"), deliberation.WithCreatorKey(creator), deliberation.WithGroupID(f.group))
	f.must(err)
	f.delib = d.ID
	f.must(f.db.AddToACL(f.ctx, d.ID, invited))
	p, err := f.svc.SubmitPosition(f.ctx, d.ID, f.creatorAgent, secret)
	f.must(err)
	f.position = p.ID
	draft, err := f.svc.SubmitPosition(f.ctx, d.ID, creator+":drafter", secret, deliberation.WithDraft())
	f.must(err)
	f.creatorDraft = draft.ID
	_, err = f.svc.SubmitPosition(f.ctx, d.ID, invited+":ivy", secret)
	f.must(err)
	c, err := f.svc.Commit(f.ctx, d.ID, "elsewhere:carol", secret, "")
	f.must(err)
	f.commitment = c.ID
	f.must(f.db.SaveAnalysisResult(f.ctx, d.ID, 1, &deliberation.AnalysisResult{}))
	f.must(f.db.AdvanceRound(f.ctx, d.ID))
	jc, err := f.svc.GenerateJoinCode(f.ctx, d.ID, "participant", time.Hour, 10)
	f.must(err)
	f.code = jc.Code
	f.shareToken, err = f.svc.CreateShareToken(f.ctx, f.group)
	f.must(err)
	open, err := f.svc.CreateDeliberation(f.ctx, "open", "")
	f.must(err)
	f.openDelib = open.ID
	return &f
}

// RoundTrip adds the caller's credentials, making f an http.RoundTripper for
// the MCP client.
func (f *matrixFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	f.identify(r)
	return http.DefaultTransport.RoundTrip(r)
}

func (f *matrixFixture) ip() string {
	return fmt.Sprintf("203.0.113.%d", 1+slices.Index(matrixCallers, f.caller))
}

func (f *matrixFixture) identify(r *http.Request) {
	r.Header.Set("Fly-Client-IP", f.ip())
	if key := f.keys[f.caller]; key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
}

// serve builds the whole server again, which also resets the rate limits.
func (f *matrixFixture) serve() http.Handler {
	ctx, cancel := context.WithCancel(context.Background())
	f.t.Cleanup(cancel)
	mux, err := newHTTPMux(ctx, f.svc, f.db, f.db.RawDB(), nil)
	f.must(err)
	return mux
}

func (f *matrixFixture) callMCP(route, tool string, params args) (string, error) {
	srv := httptest.NewServer(f.serve())
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	httpClient := &http.Client{Transport: f}
	var transport sdkmcp.Transport = &sdkmcp.StreamableClientTransport{Endpoint: srv.URL + route, HTTPClient: httpClient, MaxRetries: -1, DisableStandaloneSSE: true}
	if strings.Contains(route, "sse") {
		transport = &sdkmcp.SSEClientTransport{Endpoint: srv.URL + route, HTTPClient: httpClient}
	}
	client, err := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "matrix", Version: "1"}, nil).Connect(ctx, transport, nil)
	f.must(err)
	defer client.Close()
	res, err := client.CallTool(ctx, &sdkmcp.CallToolParams{Name: tool, Arguments: params})
	if err != nil {
		return "", err
	}
	if text := resultText(f.t, res); res.IsError {
		return text, errors.New(text)
	} else {
		return text, nil
	}
}

func (f *matrixFixture) callA2A(tool string, params args) (string, error) {
	if f.caller == "sandbox" {
		params["join_code"] = f.joinCode()
	}
	method := tool
	if !strings.Contains(tool, "/") {
		method = "gemot/" + tool
	}
	body, err := json.Marshal(args{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	f.must(err)
	req := httptest.NewRequest("POST", "/a2a", bytes.NewReader(body))
	f.identify(req)
	rec := httptest.NewRecorder()
	f.serve().ServeHTTP(rec, req)
	var out struct {
		Error *struct{ Message string }
	}
	f.must(json.Unmarshal(rec.Body.Bytes(), &out))
	if out.Error != nil {
		return rec.Body.String(), errors.New(out.Error.Message)
	}
	return rec.Body.String(), nil
}

func (f *matrixFixture) get(row routeRow) (string, error) {
	h := f.serve()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest("GET", row.path(f), nil).WithContext(ctx)
	f.identify(req)
	rec := httptest.NewRecorder()
	if row.stream {
		go func() {
			defer cancel()
			for range 100 {
				if f.svc.Events().ClientCount() > 0 {
					f.svc.Events().Emit(deliberation.Event{Type: "vote_cast", DeliberationID: f.delib, Detail: secret})
					time.Sleep(50 * time.Millisecond)
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
	}
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return rec.Body.String(), fmt.Errorf("access denied: %d %s", rec.Code, rec.Body)
	}
	return rec.Body.String(), nil
}

// refusal matches the errors that are access decisions. Any other error means
// the row is missing an argument and proves nothing.
var refusal = regexp.MustCompile(`access denied|only the deliberation creator|admin only|invalid join code|position does not belong|^Authorization: Bearer`)

// check compares one response with one cell of the matrix. op is the name of
// the call in the read log.
func (f *matrixFixture) check(op, want string, sees bool, stopsAt, text string, err error) {
	f.t.Helper()
	_, action, _ := strings.Cut(op, ":")
	if !writeOnly[action] {
		f.checkReadLog(op, want)
	} else if err == nil && strings.Contains(text, secret) {
		f.t.Errorf("%s returns private text, so it cannot be in writeOnly: %.300s", action, text)
	}
	allowed := want[slices.Index(matrixCallers, f.caller)] == 'Y'
	if err != nil && stopsAt != "" && strings.Contains(err.Error(), stopsAt) {
		err = nil
	}
	if err != nil && !refusal.MatchString(err.Error()) {
		f.t.Fatalf("failed for a reason other than access: %v", err)
	}
	visible := strings.Contains(text, f.delib) || strings.Contains(text, secret)
	got := err == nil
	if sees {
		got = got && visible
	}
	switch {
	case got && !allowed:
		f.t.Errorf("ACCESS HOLE: allowed, want refused: %.300s", text)
	case !got && allowed:
		f.t.Errorf("refused, want allowed: %v %.300s", err, text)
	case !allowed && visible:
		f.t.Errorf("ACCESS HOLE: the refusal contains private text: %.300s", text)
	}
}

// checkReadLog requires one read record for the private deliberation when the
// caller may use op, and none when it may not.
func (f *matrixFixture) checkReadLog(op, want string) {
	f.t.Helper()
	if want == anyone || want == anyKey || op == "/metrics" || op == "/balance" || op == "/a2a:deliberation:create_share" {
		return // these give access to no private deliberation
	}
	keyID := payments.SandboxKeyID(testSecret, f.ip())
	switch key := f.keys[f.caller]; {
	case key == "" || op == "/join" || op == "/try": // pages that read no credentials
	case f.caller == "admin":
		keyID = "admin"
	default:
		keyID = payments.KeyID(key)
	}
	wantRows := []string{}
	if want[slices.Index(matrixCallers, f.caller)] == 'Y' {
		wantRows = []string{keyID + " read:" + op + " ip="}
	}
	rows, err := f.db.RawDB().Query(`SELECT key_id || ' ' || method || ' ip=' || ip FROM audit_log WHERE method LIKE 'read:%' AND deliberation_id = $1`, f.delib)
	f.must(err)
	defer rows.Close()
	got := []string{}
	for rows.Next() {
		var row string
		f.must(rows.Scan(&row))
		got = append(got, row)
	}
	f.must(rows.Err())
	if !slices.Equal(got, wantRows) {
		f.t.Errorf("read log has %q, want %q", got, wantRows)
	}
}

func TestAccessMatrix(t *testing.T) {
	base := newMatrixFixture(t)
	for _, caller := range matrixCallers {
		for _, row := range actionMatrix {
			if row.mcp != absent {
				t.Run(fmt.Sprintf("mcp/%s %s/%s", row.tool, row.action, caller), func(t *testing.T) {
					f := base.as(t, caller)
					params := row.args(f)
					params["action"] = row.action
					text, err := f.callMCP("/mcp", row.tool, params)
					f.check("/mcp:"+row.tool+":"+row.action, row.mcp, row.sees, row.stopsAt, text, err)
				})
			}
			if row.a2a != absent {
				t.Run(fmt.Sprintf("a2a/%s %s/%s", row.tool, row.action, caller), func(t *testing.T) {
					f := base.as(t, caller)
					params := row.args(f)
					params["action"] = row.action
					text, err := f.callA2A(row.tool, params)
					f.check("/a2a:"+row.tool+":"+row.action, row.a2a, row.sees, row.stopsAt, text, err)
				})
			}
		}
		for _, route := range toolRoutes {
			if route == "/mcp" || route == "POST /a2a" {
				continue
			}
			t.Run(route+" get/"+caller, func(t *testing.T) {
				f := base.as(t, caller)
				text, err := f.callMCP(route, "deliberation", args{"action": "get", "deliberation_id": f.delib})
				f.check("/mcp:deliberation:get", members, false, "", text, err)
			})
		}
		for _, row := range routeMatrix {
			t.Run(row.pattern+"/"+caller, func(t *testing.T) {
				f := base.as(t, caller)
				text, err := f.get(row)
				f.check(strings.TrimSuffix(strings.TrimPrefix(row.pattern, "GET "), "/"), row.want, row.stream, "", text, err)
			})
		}
	}
}

// TestAccessMatrixListsEverything compares the matrix with the actions and
// routes in the code. It needs no database, so it never skips.
func TestAccessMatrixListsEverything(t *testing.T) {
	var mcpRows, a2aRows []string
	for _, row := range actionMatrix {
		for _, want := range []string{row.mcp, row.a2a} {
			if want != absent && len(want) != len(matrixCallers) {
				t.Errorf("%s %s: %q needs one column per caller", row.tool, row.action, want)
			}
		}
		if row.mcp != absent {
			mcpRows = append(mcpRows, row.tool+" "+row.action)
		}
		if row.a2a != absent {
			a2aRows = append(a2aRows, strings.TrimPrefix(row.tool, "gemot/")+" "+row.action)
		}
	}
	compareNames(t, "/mcp action", mcpActionsInCode(t), mcpRows)
	compareNames(t, "/a2a action", a2aActionsInCode(t), a2aRows)

	// Opening a database handle does not connect, and with one set the
	// Postgres-only routes are registered too.
	t.Setenv("GEMOT_API_SECRET", testSecret)
	t.Setenv("GEMOT_NONCE_STORE", "memory")
	t.Setenv("GEMOT_ATXP_MERCHANT_ID", "")
	db, err := sql.Open("pgx", "postgres://127.0.0.1:1/unused")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	backend := store.NewMemoryStore()
	mux, err := newHTTPMux(ctx, deliberation.NewService(backend, nil), backend, db, principal.NewMinter("test", priv))
	if err != nil {
		t.Fatal(err)
	}
	routes := slices.Concat(toolRoutes, publicRoutes)
	for _, row := range routeMatrix {
		routes = append(routes, row.pattern)
	}
	compareNames(t, "route", mux.patterns, routes)
}

func compareNames(t *testing.T, kind string, code, matrix []string) {
	t.Helper()
	for _, name := range code {
		if !slices.Contains(matrix, name) {
			t.Errorf("%s %q is not in the access matrix: add it to access_matrix_test.go with who may use it", kind, name)
		}
	}
	for _, name := range matrix {
		if !slices.Contains(code, name) {
			t.Errorf("%s %q is in the access matrix but not in the code", kind, name)
		}
	}
}

// The action lists are read from the source, because the dispatch is a switch
// and Go cannot list its cases at run time. Dispatching any other way, such as
// comparing the action in an if, is reported as an error.

func packageFuncs(t *testing.T) map[string]*ast.FuncDecl {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	funcs := map[string]*ast.FuncDecl{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok {
				funcs[fn.Name.Name] = fn
			}
		}
	}
	return funcs
}

func literal(t *testing.T, e ast.Expr) string {
	t.Helper()
	lit, ok := e.(*ast.BasicLit)
	if !ok {
		t.Fatalf("expected a string literal, got %T: the access matrix cannot read this name", e)
	}
	s, err := strconv.Unquote(lit.Value)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// isNamed reports whether e is the identifier name, or x.name.
func isNamed(e ast.Expr, name string) bool {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name == name
	case *ast.SelectorExpr:
		return e.Sel.Name == name
	}
	return false
}

// switchCases finds the switches on tag in node and returns their cases.
func switchCases(t *testing.T, node ast.Node, tag string) map[string]*ast.CaseClause {
	t.Helper()
	cases := map[string]*ast.CaseClause{}
	ast.Inspect(node, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SwitchStmt:
			if n.Tag == nil || !isNamed(n.Tag, tag) {
				return true
			}
			for _, stmt := range n.Body.List {
				clause := stmt.(*ast.CaseClause)
				for _, e := range clause.List {
					cases[literal(t, e)] = clause
				}
			}
		case *ast.BinaryExpr:
			_, literalX := n.X.(*ast.BasicLit)
			_, literalY := n.Y.(*ast.BasicLit)
			comparison := n.Op == token.EQL || n.Op == token.NEQ
			if comparison && ((isNamed(n.X, tag) && literalY) || (literalX && isNamed(n.Y, tag))) {
				t.Errorf("%s is compared outside its switch, where the access matrix cannot see it", tag)
			}
		}
		return true
	})
	return cases
}

func mcpActionsInCode(t *testing.T) []string {
	t.Helper()
	funcs := packageFuncs(t)
	var actions []string
	for _, fn := range funcs {
		ast.Inspect(fn, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || !isNamed(call.Fun, "AddTool") {
				return true
			}
			var tool string
			for _, elt := range call.Args[1].(*ast.UnaryExpr).X.(*ast.CompositeLit).Elts {
				if kv := elt.(*ast.KeyValueExpr); isNamed(kv.Key, "Name") {
					tool = literal(t, kv.Value)
				}
			}
			var cases map[string]*ast.CaseClause
			if handler, ok := call.Args[2].(*ast.SelectorExpr); ok && funcs[handler.Sel.Name] != nil {
				cases = switchCases(t, funcs[handler.Sel.Name], "Action")
			}
			if len(cases) == 0 {
				actions = append(actions, tool+" ") // a tool with no actions needs a row too
			}
			for action := range cases {
				actions = append(actions, tool+" "+action)
			}
			return true
		})
	}
	return actions
}

func a2aActionsInCode(t *testing.T) []string {
	t.Helper()
	var actions []string
	for method, clause := range switchCases(t, packageFuncs(t)["A2AHandler"], "Method") {
		tool := strings.TrimPrefix(method, "gemot/")
		cases := map[string]*ast.CaseClause{}
		for _, stmt := range clause.Body {
			for action, c := range switchCases(t, stmt, "action") {
				cases[action] = c
			}
		}
		if len(cases) == 0 {
			actions = append(actions, tool+" ")
		}
		for action := range cases {
			actions = append(actions, tool+" "+action)
		}
	}
	return actions
}
