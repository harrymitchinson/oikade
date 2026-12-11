# Planning

How Oikade's work is planned, decided and built, by the user and by agents working in parallel. It's for the user and for every agent: the rules agents work under are here, and `AGENTS.md` sums them up.

The plan is written down in one place, and the user decides anything that's expensive to reverse. The user reviews designs, not diffs.

## Where things live

| What | Where |
|---|---|
| Ideas, features, steps, designs and their discussion | `plan/`, a folder in the main checkout that is its own git repository |
| Releases | `plan/releases/<name>.md` (`v0.1.0`, `v0.2.0`, …) |
| Manual checks on real devices | `plan/docs/manual-testing.md` |
| PRs, code review and CI | GitHub |
| "Not doing" | The README |
| How Oikade works | The README and the guides in `docs/` for users, `docs/architecture.md` for the internals, `docs/plugin-contract.md` for plugins, and each plugin's README in `plugins/<name>` |
| This workflow, and the rules agents work under | This file, `AGENTS.md`, `.claude/` and `hack/` |

`plan/` is the source of truth for the plan and for every design. The repo keeps no copy of a design: the feature's issue, with its comments, is the record of why. The docs in the repo say how things work, and name the issue for why.

`OIK-N` is the issue in `plan/*/OIK-N-*/`. A `#N` in an older PR, commit or doc names a GitHub issue that has been deleted, and older PRs and commits link issues in a Linear workspace that no longer exists.

### The plan's layout

`plan/` is gitignored here, and kept only in the main checkout, which every worktree shares. Nothing pushes it anywhere: the user keeps it only on this machine.

```
plan/
  triage/ backlog/ design-review/ todo/ in-progress/ in-review/ done/ canceled/ duplicate/
    OIK-288-steps-as-a-checklist/   an issue: its status is the folder it's in
      issue.md                      front matter, then the description
      comments/
        2026-11-14T09-55-33Z-oikade-agent.md   a comment of its own, named for its time and author
      files/                        uploads its description and comments link
  releases/v0.2.0.md                a release: goal, exit criteria, why it sits there
  docs/manual-testing.md            documents
  next-id                           the next issue's number
```

- **Front matter** is one `key: value` a line between two `---` lines, each value JSON, which YAML reads as well: `title`, `aliases` (the issue's ID, so Obsidian with `plan/` as its vault resolves `[[OIK-N]]` and finds each mention of it), `release`, `parent` (a sub-issue's feature), `labels`, `blocked-by`, the times, `links` (PRs older than the plan's folder) and `status-history`.
- **The status history** says who moved the issue and when: `2026-11-18T15:34:33Z Design Review -> Todo by the user`. `hack/plan` adds a line whenever it moves an issue, and the plan's git history has the rest.
- **Every write is one commit,** made by `hack/plan` under the plan's lock (`plan/.git/plan.lock`), since sessions share the plan. Changes the user made by hand are committed first, on their own.
- **IDs are never reused.** A new issue takes the next number after the highest any issue has had.
- **The user reads and edits it as files,** in an editor or Finder. Agents read it with their file tools, and change it only through `hack/plan`.

## Ideas, features and releases

- **An idea is an issue in Triage,** and only one that needs the user's decision or input before it's built. `hack/plan idea` adds one, and `hack/plan promote` moves it to Backlog, or Design Review, once it's going to be built.
- **A bug or follow-up that needs no design skips Triage.** An agent files it straight into Todo, with the Bug label for a bug and a comment on why, so agents build it without waiting for the user.
- **A feature is a top-level issue,** and its PR-sized steps are the checklist lines under its `## Steps` heading, in order: `- [ ] <step>: <scope>. Acceptance: <outcome> (<test layer>)`.
- **A step is identified by its place in the list,** so lines are only added at the end. `hack/plan edit` refuses to reorder, reword or remove one, and a line that's no longer needed is ticked instead.
- **A step is a sub-issue only when it needs its own discussion or is built in another repo.** A feature's steps are all lines or all sub-issues, and `hack/plan issue --parent` refuses a feature that has lines. A feature with neither is a single step.
- **"Blocked by" is only for dependencies between features.** Steps are ordered by their place in the checklist, or under the feature.
- **A release is a file in `plan/releases/`.** Its description gives the goal, the exit criteria and why it sits where it does. The version numbers give the order, and each issue names its release in `release`.

## Designs

A design is needed only when the work changes something expensive to reverse:

- **public API:** the package `oikade`, the `oikade` and `oikade-host` commands and their `--json`, capability names and semantics, metric names and labels, the plugin contract, Matter endpoint IDs
- **state that must survive:** the Matter bridge's setup code and fabrics, network keys
- **component boundaries:** the host, your process and plugins
- **a new driver or a new dependency**
- **anything else** an agent can't cheaply undo

### Review and approval

- **The design is written into the feature's description,** under `## Design`: Problem, Options with their cost of reversing, Recommendation, Consequences and Open questions. The feature sits in **Design Review** while it's under discussion, and the user replies in comments: they tell a session, which runs `hack/plan comment OIK-N "…"`, or write one by hand.
- **The user decides by moving it out of Design Review to Todo.** That move is the approval, and it also means "agents may start". Moving it back to Backlog says "not now".
- **The user makes the move** by telling a session "approve OIK-N", which runs `hack/plan approve OIK-N` once they allow it, by running it in their own terminal, or by moving the issue's folder from `design-review/` to `todo/` by hand.
- **`hack/plan` counts a move only if its status history says "by the user".** `approve` writes that, and so did the export from Linear for the moves the user made there. A folder that has left Design Review with no line saying so was moved by hand, which only the user does, and the next change records it as "by the user, by hand".
- **Agents never make that move on their own.** They never move an issue out of Design Review and never move one into Todo once it has been there. They run `hack/plan approve` and `hack/plan comment` only when the user asks for it in their own words in that session. `.claude/settings.json` asks the user to allow each run, which Claude Code does even in auto mode. A factory job has nobody to ask, so it starts with both denied, and `hack/plan` refuses them there (`OIKADE_FACTORY_JOB`). `hack/plan` itself can't tell the user's move from an agent's that got around this, so it holds because Claude Code asks and agents follow these docs, as with `needs-review`.
- **An approved design is fixed.** `hack/plan edit` changes only `## Steps` and below once a feature is approved. A change to the design itself is a question for the user, in a comment.
- **An approved design covers the features that build it.** A feature whose description has a `Design: OIK-M` line, where the user approved OIK-M, may be built without a review of its own, as long as it makes no decision that OIK-M's design doesn't.
- **Work with nothing expensive to reverse needs no review.** An agent files it in Backlog and may move it to Todo itself, saying why in one comment. Examples are a plugin built on the existing contract, CI, and docs. The user vetoes by moving it to Design Review.

### Designs and the docs

- **Nothing is committed for a design.** Code, docs and comments that need to cite a design name its issue.
- **The docs follow the code instead.** A step that changes how something works updates the doc that describes it in the same PR: the README and the guides for what users write and see, `docs/architecture.md` for the internals, `docs/plugin-contract.md` for the contract. These docs describe the present, with no options or history, so they never drift from the code. A design goes stale once it's built; the docs don't.
- **The earliest designs are in Done issues:** room-targeted automations (OIK-60), plugin drivers (OIK-61), the Go plugin SDK (OIK-62), release automation (OIK-63) and the rule model (OIK-64). The schedules design is in its feature, OIK-5. Each says at the top who decided which parts of it. An agent-written design is the user's decision only where it says so.

## Building: `hack/plan`

`hack/plan` is the only way skills and agents change planning state. `hack/plan help` lists its commands.

- **Ready** means a top-level issue in Todo that may be built (approved, never needed a design, or a `Design: OIK-M` line naming an approved feature), with no open blocker, unclaimed, a step left to build and fewer than three steps waiting for review. The earliest release comes first.
- **A claim is the branch `claim/OIK-N`.** `hack/plan claim OIK-N` pushes a unique empty commit to it, but only if that branch doesn't exist yet. The server checks this atomically, so exactly one of two racing agents wins. It then creates a worktree for the next step, moves the feature (and a step that's a sub-issue) to In Progress, and comments on the feature.
- **A claim means "an agent is building this now".** The agent releases it when its session stops, even with PRs still open.
- **Each step has its own branch.** Line k of OIK-N is built on `work/OIKN-stepk`. `hack/plan pr` ends its description with `Plan: part of OIK-N, step k`, and `hack/plan sync`, which `hack/plan merge` runs, ticks the line once its PR reaches main.
- **A step that's a sub-issue** is built on `work/OIK-S`, named for it, and its PR ends with `Plan: OIK-S, part of OIK-N`. `hack/plan pr` moves the step to In Review, and `hack/plan sync` to Done once its PR merges. `sync` also moves the feature to Done once every step has merged.
- **Steps stack while they wait.** An agent doesn't stop at a PR: `hack/plan step` starts the next step on top of it, and its PR's base is the step below. When a step merges, `hack/plan restack` rebases the steps above it onto main, because a squash merge gives main a new commit. At most three of a feature's steps wait at once, so a change asked for low in the stack doesn't ripple far.
- **Parallelism comes from features and stacks.** One feature's steps are built in order, because each builds on the last. Different features run at the same time.
- **Stale claims are visible.** `hack/plan claims` flags any claim with no commit on it or its step branches for 24 hours. `hack/plan release` gives one up, and refuses to delete a claim branch that has commits unless it's forced.
- **Shared checkout.** Sessions share one checkout and its git index, so each works in its own worktree and stages explicit paths only.
- **Branches named `claim/*` and `work/*` are reserved** for claims and their steps. PRs merge with squash, bottom of a stack first.

### A step in another repo

A step can be built in another repo, such as a plugin's own (OIK-115). Its sub-issue says so with a line `Repo: OWNER/NAME`.

- `hack/plan` adds that repo as a git remote of this checkout (`plan-OWNER-NAME`), reached over SSH or HTTPS as `origin` is, so pushes use the same credentials.
- It gives the step its own worktree from that repo's `main`, and opens, shows and merges its PR there, naming it `OWNER/NAME#N`. The claim and the plan stay here.
- Such a step never stacks: its base is always its repo's `main`.
- The repo needs a `main` first (`hack/plan repo init OWNER/NAME` commits a README to an empty one), workflows named `Tests` and `Lint`, since `hack/plan merge` waits for both, and the oikade-agent App given access to it, which only the user can do.

## Merging

The user's review is the design, before any code. Code is vouched for by CI, the code-review skill and the tests.

### Testing

- **Agents never run the journeys within a step.** The bar for every PR is `make test`, which runs a real host with simulated devices. CI doesn't run the journeys on PRs: main runs them after each merge, nightly and before a release. If they break on main, fix it forward in a new PR.
- **Test at the lowest level that shows the behaviour.** Mappings, coalescing and endpoint IDs in unit tests, the host in `test/host`, Matter commissioning in an in-process node test (a Go controller talking to the node). Don't add a journey per feature: `test/journeys` keeps a few, across components.

### Who merges

- **Agents merge every step** once its checks pass, with `hack/plan merge OIK-N PR`.
- **A merge runs under the feature's claim.** The session building the feature merges under its own. If nobody holds one, as once that session has released it, the merge takes the claim while it runs, so an approved step still merges. Only the session holding a claim merges under it.
- **It merges only the bottom of a stack,** with every check passed, and up to date with main or behind a main that hasn't changed any of its files since it branched (OIK-234). So parallel PRs don't rebase and rerun CI for each other, and a PR that shares a file with a newer main still rebases first.
- **Tests and Lint run again on main after every merge,** since two PRs can pass alone but not together. A failure there is fixed forward in a new PR.
- **Without `needs-review` on it or its feature, that's all,** whatever the diff touches, CI and the agents' own tooling included. Otherwise it's held for the user, and merges only once their Approve covers its head.
- **Nothing waits for the user by default** (OIK-115). `needs-review` is theirs to add, to a feature (a label in the plan) or to one PR, when they want to read the code first. Agents don't add it: a step that needs the user's decision asks in the feature's comments (`hack/plan note`) instead.
- **One change still needs the user's hand:** `.claude/settings.json`, which Claude Code's auto mode won't let an agent loosen, so the user applies a change an agent proposes there.
- **There's no floor** (OIK-115), and the user chose that knowing the trade: a PR that changes `.claude/settings.json`, `hack/plan`, `hack/owner-approval` or the review-gate workflows merges like any other. So the deny list and `needs-review` hold because agents follow these docs and auto mode's classifier, not because a merge check enforces them.
- **Approving is the whole review.** Once the user approves a held PR, the agent merges it with `hack/plan merge` like any other step, so the user never has to merge. `hack/owner-approval` decides whether the Approve covers the PR as it is now, and `hack/plan merge` runs main's copy, never the PR's. A merge on the user's Approve isn't labelled `agent-merged`, since they've reviewed it.
- **`needs-review` on a feature** holds all of its PRs for the user: `hack/plan pr` copies the label to each.
- **`agent-merged` marks every agent merge,** and `hack/plan digest` lists the last week's, so the user can skim what changed. They don't need to remove the label.

## The factory

`hack/factory` keeps agents building while the user is away, and asks them only what's theirs to decide (OIK-410). It's a script with no LLM in it: launchd runs `hack/factory tick` every 5 minutes on the user's laptop, while they're logged in and it's awake.

- **Each job is a fresh session.** A tick starts `/work OIK-N --factory` on each ready feature (`hack/plan ready`), each in its own `claude -p` process, up to 3 at once. A job builds one step, merges it and exits, so no session builds up context. The plan, branches and PRs carry state from one job to the next, and `hack/plan note` carries anything else a later step needs.
- **It fixes before it builds.** While Tests, Lint, Journeys or Fuzz is red on main, a tick builds nothing. It files a Bug naming the red runs and starts `/work OIK-N --factory fix main` on it, which fixes main forward. Builds start again once each workflow's newest run on main has passed, so a rerun of a red run holds them until it ends. Then the factory cancels its Bug, unless a job is on it, has left a PR or a question on it, or has made it a flake's Bug. Otherwise a step's PR that's red or conflicts with its base, whose feature is in Todo, In Progress or In Review with no job or claim on it, gets `/work OIK-N --factory fix #PR` before any build. A fix isn't started again on runs or a PR head that fix jobs have already ended on, nor after 3 fix jobs on main or on one PR before it's green, nor once two failed jobs stop main's Bug. A job that `stop --now` ended or that hit a usage limit doesn't count. Then main waits on the user in the inbox, or the PR's feature stops, until main or the PR is green, or `hack/factory retry main` or `retry OIK-N`.
- **It keeps designs moving.** A design job runs the design skill in its Factory mode, and changes only the plan, so it runs while main is red too:
  - The user's comment on a design in Design Review, newer than any agent's there and than its move into Design Review, gets `/design OIK-N --factory revise` before any build, which revises the design and replies. It waits until the comment is 15 minutes old, since a session the user commented through answers it itself.
  - A ready feature that has been through Design Review, so the user approved it, but has no steps, gets `/design OIK-N --factory steps`, which writes them, in place of a build.
  - While fewer than 5 designs wait in Design Review, counting what running drafts may add, a feature in Backlog gets `/design OIK-N --factory draft`: a design for the user's review, or its steps and a move to Todo if it needs none. The earliest release goes first, and it skips sub-issues, features with an open blocker, those Parked, and those the user moved back to Backlog, which says "not now".
  - A design job that ends with its work undone without asking (no steps, no reply since it started, or the feature still in Backlog) failed, so it isn't started again and again.
- **The user starts and stops it.** `hack/factory start` loads the launchd job, which runs again after a restart until it's stopped. `hack/factory stop` starts nothing new, and stops once the running jobs finish their step. `stop --now` ends them at once: their pushed branches stay, and the next job on each feature resumes from them. The user can also ask any session to stop it.
- **It runs main's code.** The launchd job runs `hack/factory` from its own worktree, `.claude/worktrees/factory`, which each tick moves to `origin/main`, and jobs start there.
- **A job ends with a summary:** what it did, the choices it made itself, what it asked and what it couldn't check (the work and design skills' Factory modes). `hack/factory report` shows the summaries since the user last looked.
- **It asks only what's the user's.** A choice that's hard to reverse or shapes a design is a question on the issue. The job ends, and the factory starts nothing on that feature until the user answers, by telling a session (which runs `hack/plan comment`) or commenting by hand, or runs `hack/factory retry OIK-N`.
- **`hack/factory inbox` lists what waits on the user:** a red main the factory has stopped fixing, designs in Design Review, questions, features the factory stopped, PRs labelled `needs-review`, and ideas in Triage, with how to act on each. It leaves out the questions and stops of issues that have since closed, and the questions the user has answered. A macOS notification says when that list grows.
- **Guardrails.** A job has a budget of $30 (`--max-budget-usd`, which stops it after the turn that crosses it), and a day $300. Its prompt says so, and a job that spends its budget is recorded as `capped`. A feature whose jobs fail or are capped twice in a row is stopped until `hack/factory retry`, and a job started after one that failed or was capped, a retry's included, is told why. A job that hits a usage limit pauses the factory for half an hour.
- **The user can watch it work.** `hack/factory stream [ID]` follows the running jobs as `tail -f` would: what each says, a line of any thinking its session shows, the tools it calls, the calls that fail and how it ended, each job a tick starts, and what a tick notifies. It only reads, so a tick still records how each job ended.
- **Every job leaves a trail:** its session's events as they happen in `.claude/factory/logs/` (`claude -p --output-format stream-json`), and its conversation, which `claude --resume <session>` opens (`hack/factory status` names each running job's session, and `runs.jsonl` the rest).
- `FACTORY_JOBS`, `FACTORY_JOB_BUDGET`, `FACTORY_DAY_BUDGET`, `FACTORY_INTERVAL` and `FACTORY_DESIGNS` (the designs in Design Review it drafts up to), set when it starts, change the defaults.

## Agent identity

Agents act as themselves, so only the user's decisions count as the user's.

- **On GitHub, agents act through the `oikade-agent` GitHub App,** installed on this repo only. Its App ID and private key live in the macOS Keychain (service `oikade-agent`). `hack/agent-token` signs a JWT with the key and exchanges it for a one-hour installation token, which `hack/plan` uses for PR comments, labels, opening PRs and merges when it runs inside Claude Code (`CLAUDECODE=1`).
- **Agent commits** have the user as author and `oikade-agent[bot]` as committer, with the Claude trailer. Pushes use the user's git credentials.
- **In the plan, agents are the Oikade Agent.** `hack/plan` writes "by Oikade Agent" in a status history and `author: "Oikade Agent"` on a comment, and only the user's own `hack/plan approve` and `hack/plan comment` write "by the user" and `author: "the user"`. The export from Linear named its own automations' moves "by Linear", which doesn't count.
- **The switch is `CLAUDECODE=1`.** Commands the user runs with `!` inside Claude Code inherit it and act as the bot, so the user runs `hack/plan` from their own terminal. There's deliberately no override, since an agent could set it too.
- **A missing credential fails loudly.** An agent's write stops before it writes anything, with an error naming the fix. It never falls back to the user's login.
- **Some raw writes are denied.** `.claude/settings.json` denies agents the `gh pr` writes `hack/plan` makes as the bot (`create`, `comment`, `edit`, `merge`, `review`), `gh api` (it can write anything without saying so up front), the deletes that can't be undone (repos, releases and their assets, secrets, labels, runs, projects, gists and deploy keys), adding a deploy key, and repo renames and archiving, and asks the user before `hack/plan approve` or `hack/plan comment`. Other `gh` writes are allowed and act as the user, such as rerunning CI, `gh repo create` or `gh workflow run`. `make test-hack` checks that no skill or `AGENTS.md` names a denied form.
- **Labels that record the user's decisions.** `hack/plan` never removes `needs-review` or `agent-merged`.

### The review gate

"Approved by the owner" is a required check on main (`.github/workflows/review-gate.yml`).

- **It fails on a PR labelled `needs-review`** until the user's latest review is an Approve of the code at its head, as `hack/owner-approval` on main decides.
- **A restack keeps the Approve,** since the step's own diff is unchanged byte for byte, even if the user approved it while it was stacked: the earlier bases GitHub recorded for the PR give the step below. New commits don't keep it.
- **A PR the user opened passes,** since GitHub won't let them approve their own.
- **A PR can't open the gate by changing it.** GitHub runs the workflow from the PR's branch, but the check runs main's `hack/owner-approval`, and `hack/plan merge` reads the Approve itself, with main's copy, before it merges a held PR.

## Skills

| Skill | Job |
|---|---|
| `design` | Decide whether a design is needed, write it into the issue, and once the user approves it, write the steps, or, run by the factory, one of those |
| `plan` | What's next, ideas, releases and the README's "Not doing" |
| `work` | Take the next ready feature, build its steps, review them and open the PRs, or, run by the factory, one step |
| `handoff` | A handoff note, and the status and next steps on the feature, so another agent can see them |

## Not doing

- **Agents running in GitHub Actions.** The factory runs them unattended on the user's laptop instead. Actions would keep them working while it's closed, but they'd need the plan, which is only on this machine, credentials outside the Keychain, and the Go 1.27 toolchain on runners. Revisit once the factory has proven itself.
- **A second GitHub user account for agents,** or the official Claude GitHub App through `claude-code-action`. The first is ruled out, and the second would move agent work into billed Actions runs.
