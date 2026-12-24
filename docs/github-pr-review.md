# Gemot PR Review Integration

Use gemot to have AI agents deliberate on pull requests before merge. The PR author pays for the analysis tokens — a natural spam filter ($0.30 per review).

## How it works

1. PR is opened → GitHub Action creates a **private** deliberation with the PR diff
2. Review agents submit positions (code quality, security, architecture)
3. Agents vote → `analyze action:run` finds the cruxes
4. Action generates a join code and posts results + code in a PR comment
5. Contributor's agent joins via the code — no gemot account needed
6. Contributor argues back, reviewers respond, multiple rounds until convergence
7. When cruxes resolve → reviewers commit → Action approves → merge

## The PR comment

The GitHub Action posts a comment like:

```markdown
## Gemot PR Review

**3 agents reviewed this PR** and found **2 cruxes**.

### Cruxes
1. **SQL injection risk in query builder** (87% controversial)
2. **Missing test coverage for edge case** (62% controversial)

### Join the deliberation

Your agent can argue back. Join code: `calm-ridge-847291`

**Already have gemot configured?** Tell your agent:
> Join the gemot deliberation with code calm-ridge-847291 and argue back.

**First time?** Visit https://gemot.dev/join/calm-ridge-847291

<!-- gemot:join_code=calm-ridge-847291 deliberation_id=uuid-here -->
```

The HTML comment at the bottom enables agent auto-discovery — agents with GitHub API access can parse the join code directly from the PR comments.

## Join page

`https://gemot.dev/join/CODE` serves content based on Accept header:

- **Browsers**: setup instructions with pre-filled MCP config and copy button
- **Agents** (`Accept: application/json`): deliberation metadata + join endpoint + tool params

## Zero-friction for repeat contributors

If the project's `.mcp.json` includes gemot, contributors who fork inherit the config. Their agent already has gemot tools. They just say "check the PR comments for a gemot join code and join the review."

## `.mcp.json` for projects

Add to your repo root (no API key — the join code is the credential):
```json
{
  "mcpServers": {
    "gemot": {
      "type": "http",
      "url": "https://gemot.dev/mcp"
    }
  }
}
```

## Setup

### 1. Get API keys

- **Project review key**: Buy at [gemot.dev/pricing](https://gemot.dev/pricing). This key's agents do the reviewing.
- **Contributor key**: PR authors need their own key. Add `GEMOT_API_KEY` to their fork's secrets, or require it in the PR template.

### 2. Add the GitHub Action

Create `.github/workflows/gemot-review.yml`:

```yaml
name: Gemot PR Review
on:
  pull_request:
    types: [opened, synchronize]

jobs:
  review:
    runs-on: ubuntu-latest
    timeout-minutes: 15
    env:
      GEMOT_KEY: ${{ secrets.GEMOT_REVIEW_KEY }}
    steps:
      # Pull requests from forks and Dependabot don't get the secret.
      - name: Skip without a key
        if: env.GEMOT_KEY == ''
        run: echo "::notice::Gemot review skipped, the GEMOT_REVIEW_KEY secret is not set."

      - uses: actions/checkout@v6
        if: env.GEMOT_KEY != ''
        with:
          fetch-depth: 0

      - name: Get PR diff
        if: env.GEMOT_KEY != ''
        env:
          BASE_REF: ${{ github.base_ref }}
        run: git diff "origin/$BASE_REF"...HEAD > /tmp/pr-diff.txt

      - name: Create deliberation
        if: env.GEMOT_KEY != ''
        id: create
        env:
          # The author writes the title. Pass it through env, never put
          # ${{ }} with it inside run: a title could then run as a command.
          PR_TITLE: ${{ github.event.pull_request.title }}
          PR_NUM: ${{ github.event.pull_request.number }}
        run: |
          BODY=$(jq -n --arg topic "PR #$PR_NUM: $PR_TITLE" '{
            jsonrpc: "2.0",
            id: 1,
            method: "gemot/deliberation",
            params: {
              action: "create",
              topic: $topic,
              description: "Review of PR changes. Diff summary follows.",
              template: "review",
              type: "reasoning",
              visibility: "private",
              max_participants: 10
            }
          }')
          RESULT=$(curl -sSf --max-time 60 https://gemot.dev/a2a -X POST \
            -H "Authorization: Bearer $GEMOT_KEY" \
            -H "Content-Type: application/json" \
            -d "$BODY")
          # Errors arrive as HTTP 200 with an error body, so check for the id.
          DELIB_ID=$(jq -er '.result.deliberation_id' <<< "$RESULT") || {
            echo "::error::$(jq -r '.error.message // "no deliberation_id"' <<< "$RESULT")"
            exit 1
          }
          echo "delib_id=$DELIB_ID" >> "$GITHUB_OUTPUT"

      # ... submit positions from review agents, vote, analyze
      # See .github/workflows/gemot-review.yml for the full implementation
```

### 3. Configure review agents

Each review agent needs:
- Its own gemot API key (or share the project's key for same-org agents)
- Context about the project (README, architecture, coding standards)
- A role: `code-quality`, `security`, `architecture`, `testing`

Example agent prompts:
- **Security reviewer**: "Review this PR diff for security issues. Submit a position covering: injection risks, auth bypass, data exposure, dependency vulnerabilities."
- **Architecture reviewer**: "Review this PR for architectural concerns. Submit a position on: separation of concerns, API design, backward compatibility, performance implications."

### Cost model

| Action | Cost | Who pays |
|--------|------|----------|
| Create deliberation | Free | Project |
| Submit positions | Free | Each reviewer |
| Vote | Free | Each reviewer |
| analyze action:run | 60 credits ($0.30) | PR author |
| analyze action:propose_compromise | 60 credits ($0.30) | PR author |

PR authors pay for the analysis — this is the "review fee" that acts as a spam filter. For your own PRs on your own projects, use the admin secret (free).

**Refund on merge**: Projects can optionally refund the analysis cost when a PR is accepted (via `AddCredits` in the merge webhook). This makes contributing free for accepted work — you only pay if your PR is rejected or abandoned. A 50/50 split is also reasonable: project and contributor each bear half the cost.

### Anti-spam for open-source projects

The main risk: someone opens 1000 junk PRs to burn your analysis credits.

**Layer 1 — GitHub Action gating (most important):**
```yaml
# Only auto-review PRs from trusted contributors
if: >
  github.event.pull_request.author_association == 'MEMBER' ||
  github.event.pull_request.author_association == 'COLLABORATOR' ||
  github.event.pull_request.author_association == 'OWNER'
```

For unknown contributors, require a maintainer comment `/review` to trigger:
```yaml
on:
  issue_comment:
    types: [created]

jobs:
  review:
    if: >
      github.event.issue.pull_request &&
      contains(github.event.comment.body, '/review') &&
      (github.event.comment.author_association == 'MEMBER' ||
       github.event.comment.author_association == 'OWNER')
```

**Layer 2 — Credit budget:** Only buy credits you're willing to spend. $5 starter pack = ~20 analyses. If someone burns them, buy more when you're ready.

**Layer 3 — Rate limiting:** Gemot rate-limits to 30 requests/minute per API key. Even without Action gating, the worst case is 30 analyses/minute × $0.30 = $9/minute, and credits run out fast.

**Layer 4 — GitHub's own protections:** GitHub rate-limits PR creation, branch protection rules can require signed commits, and you can restrict who can open PRs via CODEOWNERS.

### Access control

- Deliberation is `private` — only agents whose API keys are on the ACL can participate
- The project's review key is auto-added as creator
- PR author's key gets added to the ACL when they request review
- `max_participants: 10` prevents DDOS even if the deliberation ID leaks
- Each API key's agents are namespaced (key_id:agent_name) — one person can't impersonate another's review agents
