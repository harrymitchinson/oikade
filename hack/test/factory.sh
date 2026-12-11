#!/usr/bin/env bash
# factory: check that hack/factory's tick starts jobs up to its cap and never
# two on one feature, that stop drains before it unloads and stop --now ends
# them, that a feature stops after two failed jobs, that a question pauses it
# until the user comments, that a usage limit or a spent budget starts
# nothing, that a red main or a red PR is fixed before anything is built,
# that designs get revisions, steps and drafts, that stream follows the jobs
# as they work, and that a closed issue's question leaves the inbox. claude, launchctl, osascript and gh are stubs on
# PATH, and so is hack/plan, so nothing reaches Claude, launchd or GitHub. Run
# by make test-hack.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
tmp=$(mktemp -d)
mkdir "$tmp/bin"
failed=0

stop_jobs() {
	touch "$tmp/modes/release-all" 2>/dev/null || true
	pkill -f "$tmp/bin/claude" 2>/dev/null || true
	pkill -f "$root/hack/factory stream" 2>/dev/null || true
	cat "$tmp"/modes/child-* 2>/dev/null | xargs kill 2>/dev/null || true
}
trap 'stop_jobs; rm -rf "$tmp"' EXIT

fail() { echo "FAIL: $*" >&2; failed=1; }

# claude does what $MODES/<issue> says, merged when it says nothing: hang until
# released, with a child as make test would be, then report a merge; merged,
# asked (with a question on the issue), fail, limit, crash or nothing at once;
# claim or claim-hang, which first take the feature's claim as hack/plan does;
# merge-claim, which leaves the claim hack/plan merge takes, or merge-live,
# that of a merge running here as $MERGE_PID; stream, which logs some of a session,
# then the rest once released; or late or late-fail, which take another turn
# after the summary, as a background review can make a session do, that
# succeeds or runs out of budget. A design job's modes are planned, which
# changes nothing, steps, which adds a step line, reply, which comments as the
# agent, reply-more, after which the user comments again, and draft, which
# moves the issue to Design Review.
cat >"$tmp/bin/claude" <<'STUB'
#!/usr/bin/env bash
for last; do :; done
issue=${last#/* }
issue=${issue%% *}
echo "$issue|$*" >>"$STUB_LOG"
echo "env|${OIKADE_FACTORY_JOB:-}" >>"$STUB_LOG"
mode=$(cat "$MODES/$issue" 2>/dev/null || echo merged)
ok() { echo '{"type":"result","is_error":false,"total_cost_usd":'"$1"',"structured_output":'"$2"'}'; }
claim() {
	git push -q origin "$(git commit-tree "HEAD^{tree}" -p HEAD -m "chore: claim $issue${1:+ $1}" -m "${2:-test 1} $(date -u +%FT%TZ) 2"):refs/heads/claim/$issue"
}
hang() {
	sleep 600 &
	echo $! >"$MODES/child-$issue"
	trap 'kill $! 2>/dev/null' EXIT
	while [[ ! -e "$MODES/release-$issue" && ! -e "$MODES/release-all" ]]; do sleep 0.05; done
	ok 1.5 '{"outcome":"merged","prs":["#1"],"summary":"Built it.","decisions":["Chose X"],"questions":[]}'
}
case "$mode" in
hang) hang ;;
claim) claim && ok 2 '{"outcome":"merged","prs":["#3"],"summary":"Built it.","decisions":[],"questions":[]}' ;;
claim-hang) claim && hang ;;
late)
	ok 1 '{"outcome":"merged","prs":["#5"],"summary":"Built it before the review came back.","decisions":[],"questions":[]}'
	echo '{"type":"result","is_error":false,"total_cost_usd":1.25,"result":"The review came back clean."}'
	;;
late-fail)
	ok 1 '{"outcome":"merged","prs":["#6"],"summary":"Built it.","decisions":[],"questions":[]}'
	echo '{"type":"result","is_error":true,"subtype":"error_max_budget_usd","errors":["Reached maximum budget ($30)"]}'
	exit 1
	;;
merge-claim) claim "to merge PR #1" && ok 2 '{"outcome":"merged","prs":["#1"],"summary":"Fixed it.","decisions":[],"questions":[]}' ;;
merge-live) claim "to merge PR #1" "$(hostname -s) $MERGE_PID" && ok 2 '{"outcome":"pr-open","prs":["#1"],"summary":"Fixed it.","decisions":[],"questions":[]}' ;;
stream)
	echo '{"type":"system","subtype":"init","session_id":"s"}'
	echo '{"type":"assistant","message":{"content":[{"type":"text","text":"Reading the issue."},{"type":"tool_use","name":"Bash","input":{"command":"make test","description":"Run the tests"}}]}}'
	while [[ ! -e "$MODES/release-$issue" && ! -e "$MODES/release-all" ]]; do sleep 0.05; done
	echo '{"type":"assistant","message":{"content":[{"type":"thinking","thinking":""},{"type":"thinking","thinking":"The test needs a fake clock."},{"type":"tool_use","name":"Edit","input":{"file_path":"'"$FACTORY_ROOT/.claude/worktrees/work-$issue"'/cmd/x.go"}}]}}'
	echo '{"type":"user","message":{"content":[{"type":"tool_result","is_error":true,"content":"Exit code 1\nFAIL"}]}}'
	echo '{"type":"assistant","message":{"content":[{"type":"tool_use","name":"StructuredOutput","input":{"outcome":"merged"}}]}}'
	ok 2 '{"outcome":"merged","prs":["#4"],"summary":"Built the stream.","decisions":[],"questions":["Which width?"]}'
	;;
nothing) ok 0.1 '{"outcome":"nothing","summary":"It was claimed.","decisions":[],"questions":[]}' ;;
planned) ok 1 '{"outcome":"planned","summary":"Planned it.","decisions":[],"questions":[]}' ;;
steps)
	printf '\n## Steps\n\n- [ ] Build it: all of it. Acceptance: it works (unit)\n' >>"$(compgen -G "$PLAN_DIR/*/$issue-*/issue.md" | head -1)"
	ok 1 '{"outcome":"planned","summary":"Wrote its steps.","decisions":[],"questions":[]}'
	;;
reply | reply-more)
	c="$(compgen -G "$PLAN_DIR/*/$issue-*" | head -1)/comments"
	mkdir -p "$c"
	t=$(date -u +%FT%TZ)
	printf -- '---\nauthor: "Oikade Agent"\ncreated: "%s"\n---\n\nRevised it.\n' "$t" >"$c/${t//:/-}-oikade-agent.md"
	if [[ "$mode" == reply-more ]]; then
		sleep 1.1
		t=$(date -u +%FT%TZ)
		printf -- '---\nauthor: "the user"\ncreated: "%s"\n---\n\nOne more thing.\n' "$t" >"$c/${t//:/-}-the-user.md"
	fi
	ok 1 '{"outcome":"planned","summary":"Revised the design.","decisions":["Kept it small"],"questions":[]}'
	;;
draft)
	mkdir -p "$PLAN_DIR/design-review"
	mv "$PLAN_DIR"/backlog/"$issue"-* "$PLAN_DIR/design-review/"
	ok 1 '{"outcome":"planned","summary":"Drafted a design.","decisions":[],"questions":[]}'
	;;
merged) ok 2 '{"outcome":"merged","prs":["#2"],"summary":"Built the step.","decisions":["Kept the old name"],"questions":[]}' ;;
asked)
	d=$(compgen -G "$PLAN_DIR/*/$issue-*" | head -1)
	c="${d:-$PLAN_DIR/todo/$issue-a-feature}/comments"
	mkdir -p "$c"
	t=$(date -u +%FT%TZ)
	printf -- '---\nauthor: "Oikade Agent"\ncreated: "%s"\n---\n\nQuestion: which name?\n' "$t" >"$c/${t//:/-}-oikade-agent.md"
	ok 1 '{"outcome":"asked","summary":"Stopped to ask.","decisions":[],"questions":["Which name?"]}'
	;;
fail) echo '{"type":"result","is_error":true,"subtype":"error_max_budget_usd","total_cost_usd":30,"errors":["Reached maximum budget ($30)"]}'; exit 1 ;;
limit) echo '{"type":"result","is_error":true,"total_cost_usd":0.5,"result":"Claude AI usage limit reached"}'; exit 1 ;;
crash) echo boom >&2; exit 1 ;;
esac
STUB

# issue files OIK-90, or the ID $MODES/issue-id names, keeping its body; state
# moves an issue; and sync lets the job $MODES/sync-release names end, and
# waits for it, as one can between a tick's reap and its fixes.
cat >"$tmp/plan-stub" <<'STUB'
#!/usr/bin/env bash
echo "plan|$*" >>"$STUB_LOG"
case "$1" in
ready) cat "$MODES/ready" 2>/dev/null || true ;;
issue)
	id=$(cat "$MODES/issue-id" 2>/dev/null || echo OIK-90)
	mkdir -p "$PLAN_DIR/todo/$id-main-is-red"
	printf -- '---\ntitle: "%s"\n---\n' "$2" >"$PLAN_DIR/todo/$id-main-is-red/issue.md"
	cp "$3" "$MODES/issue-body"
	echo "$id"
	;;
state)
	d=$(tr '[:upper:]' '[:lower:]' <<<"$3")
	mkdir -p "$PLAN_DIR/$d"
	mv "$PLAN_DIR"/*/"$2"-* "$PLAN_DIR/$d/"
	;;
sync)
	if [[ -s "$MODES/sync-release" ]]; then
		i=$(cat "$MODES/sync-release")
		touch "$MODES/release-$i"
		while pgrep -f "/bin/claude -p .*/[a-z]* $i --factory" >/dev/null; do sleep 0.05; done
	fi
	;;
esac
STUB

cat >"$tmp/bin/launchctl" <<'STUB'
#!/usr/bin/env bash
echo "launchctl|$*" >>"$STUB_LOG"
case "$1" in
print) [[ -e "$MODES/loaded" ]] ;;
bootstrap) touch "$MODES/loaded" ;;
bootout) rm -f "$MODES/loaded" ;;
esac
STUB

cat >"$tmp/bin/osascript" <<'STUB'
#!/usr/bin/env bash
for last; do :; done
echo "notify|$last" >>"$STUB_LOG"
STUB

# gh lists main's runs of a workflow from $MODES/runs-<workflow>, the open PRs
# from $MODES/pr-*.json and the claims from $MODES/claims.
cat >"$tmp/bin/gh" <<'STUB'
#!/usr/bin/env bash
case "$1 $2" in
"run list")
	while [[ $# -gt 0 && "$1" != --workflow ]]; do shift; done
	cat "$MODES/runs-$2" 2>/dev/null || echo '[]'
	;;
"pr list") if [[ " $* " != *" --label "* ]]; then cat "$MODES"/pr-*.json 2>/dev/null | jq -s .; fi ;;
"api "*) cat "$MODES/claims" 2>/dev/null || echo '[]' ;;
esac
STUB
chmod +x "$tmp/bin/"* "$tmp/plan-stub"

export PATH="$tmp/bin:$PATH" STUB_LOG="$tmp/log" MODES="$tmp/modes" MERGE_PID=$$
export FACTORY_ROOT="$tmp/root" FACTORY_STATE="$tmp/state" FACTORY_WORKTREE="$tmp/wt" FACTORY_PLAN="$tmp/plan-stub"
export FACTORY_PLIST="$tmp/LaunchAgents/test.factory.plist" FACTORY_LABEL=test.factory PLAN_DIR="$tmp/plan"
export GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=test@example.com GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=test@example.com
mkdir -p "$FACTORY_ROOT" "$FACTORY_WORKTREE/hack"
ln -s "$root/hack/factory" "$FACTORY_WORKTREE/hack/factory"

factory() { "$root/hack/factory" "$@" 2>&1; }
tick() { factory tick >>"$tmp/out"; }
started() { grep -c "^$1|" "$STUB_LOG" || true; }
ready() { printf '%s\t-\tA feature\n' "$@" >"$MODES/ready"; }
mode() { echo "$2" >"$MODES/$1"; }
logged() { grep -qF -- "$1" "$STUB_LOG"; }

# runs WORKFLOW ID:CONCLUSION[:ATTEMPT]...: main's runs of WORKFLOW, newest
# first. A conclusion of running is a run that hasn't finished.
runs() {
	local w="$1"
	shift
	printf '%s\n' "$@" | jq -Rn '[inputs | split(":") | {databaseId: (.[0] | tonumber), attempt: (.[2] // "1" | tonumber),
		status: (if .[1] == "running" then "in_progress" else "completed" end),
		conclusion: (if .[1] == "running" then "" else .[1] end),
		headSha: "abc1234def", url: "https://github.com/o/r/actions/runs/\(.[0])"}]' >"$MODES/runs-$w"
}

# pr N PLAN BRANCH MERGEABLE HEAD [WORKFLOW/CHECK:CONCLUSION]...: an open PR,
# as gh pr list gives it, whose body ends with the PLAN line, on a feature in
# Todo. A CONCLUSION of RUNNING is a check that hasn't finished.
pr() {
	local n="$1" plan="$2" branch="$3" mergeable="$4" head="$5" f
	shift 5
	f=$(grep -oE 'OIK-[0-9]+' <<<"$plan" | tail -1)
	compgen -G "$PLAN_DIR/*/$f-*" >/dev/null || mkdir -p "$PLAN_DIR/todo/$f-a-feature"
	printf '%s\n' "$@" | jq -Rn --argjson n "$n" --arg plan "$plan" --arg b "$branch" --arg m "$mergeable" --arg h "$head" '
		{number: $n, headRefName: $b, headRefOid: $h, isDraft: false, mergeable: $m, body: "The step.\n\n\($plan)",
		statusCheckRollup: [inputs | select(. != "") | capture("^(?<w>[^/]*)/(?<c>[^:]*):(?<s>.*)$")
			| {__typename: "CheckRun", workflowName: .w, name: .c, status: (if .s == "RUNNING" then "IN_PROGRESS" else "COMPLETED" end),
				conclusion: (if .s == "RUNNING" then "" else .s end)}]}' >"$MODES/pr-$n.json"
}

# issue STATUS ID [FRONT_MATTER]...: an issue in STATUS's folder, with these
# lines in its front matter.
issue() {
	local d="$PLAN_DIR/$1/$2-an-issue"
	mkdir -p "$d/comments"
	{
		echo ---
		echo "title: \"$2\""
		shift 2
		[[ $# -eq 0 ]] || printf '%s\n' "$@"
		printf -- '---\n\nThe issue.\n'
	} >"$d/issue.md"
}
APPROVED='status-history: ["2026-12-01T00:00:00Z Backlog -> Design Review by Oikade Agent", "2026-12-02T00:00:00Z Design Review -> Todo by the user"]'

# comment ID AUTHOR TIME: a comment on ID.
comment() {
	local c
	c="$(compgen -G "$PLAN_DIR/*/$1-*" | head -1)/comments"
	mkdir -p "$c"
	printf -- '---\nauthor: "%s"\ncreated: "%s"\n---\n\nA comment.\n' "$2" "$3" >"$c/${3//:/-}-$(tr ' ' - <<<"$2").md"
}

# within SECONDS CMD...: wait for CMD to succeed.
within() {
	local i
	for i in $(seq $(($1 * 20))); do
		if "${@:2}"; then return 0; fi
		sleep 0.05
	done
	return 1
}
streamed() { grep -qF -- "$1" "$tmp/stream"; }
stream_ended() { ! kill -0 "$spid" 2>/dev/null; }

# gone ISSUE: wait for the job on ISSUE to end.
gone() {
	local i
	for i in $(seq 100); do
		pgrep -f "$tmp/bin/claude .*/[a-z]* $1 --factory" >/dev/null || return 0
		sleep 0.05
	done
	fail "the job on $1 didn't end"
}
release() { touch "$MODES/release-$1"; gone "$1"; }

fresh() {
	stop_jobs
	rm -rf "$FACTORY_STATE" "$MODES" "$PLAN_DIR" "$tmp/LaunchAgents"
	mkdir -p "$MODES" "$PLAN_DIR/todo"
	: >"$STUB_LOG"
}

# --- tick starts jobs up to the cap, one a feature
fresh
ready OIK-1 OIK-2 OIK-3 OIK-4
for i in 1 2 3 4; do mode "OIK-$i" hang; done
tick
tick
for i in 1 2 3; do
	[[ "$(started "OIK-$i")" == 1 ]] || fail "tick should start one job on OIK-$i, got $(started "OIK-$i")"
done
[[ "$(started OIK-4)" == 0 ]] || fail "tick started a 4th job, past FACTORY_JOBS=3"
logged "OIK-1|-p --permission-mode auto --max-budget-usd 30 --output-format stream-json --verbose" || fail "a job should be claude -p in auto mode with a budget, logging as it goes"
logged "/work OIK-1 --factory" || fail "a job should run the work skill in factory mode"
logged "--append-system-prompt This job can spend up to \$30" || fail "a job should be told its budget"
logged "The last factory job on OIK-1" && fail "a feature's first job shouldn't be told of a failure"
logged '--disallowedTools Bash(hack/plan approve*) Bash(*/hack/plan approve*) Bash(* hack/plan approve*) Bash(hack/plan comment*) Bash(*/hack/plan comment*) Bash(* hack/plan comment*) -- /work OIK-1' || fail "a job should start with the user's own hack/plan commands denied, since nobody is there to ask"
logged "--session-id" || fail "a job should have a session ID, so the user can resume it"
grep -q '"session"' "$FACTORY_STATE"/jobs/*OIK-1.json || fail "the job's file should name its session"
logged "env|1" || fail "a job should run with OIKADE_FACTORY_JOB set, so hack/plan refuses the user's own commands"

# A job that ends frees its slot for the next ready feature.
ready OIK-2 OIK-3 OIK-4
release OIK-1
tick
[[ "$(started OIK-4)" == 1 ]] || fail "a finished job should free its slot for OIK-4"
out=$(factory status)
grep -q "OIK-2  started" <<<"$out" || fail "status should list the running jobs, got: $out"
grep -q "claude --resume" <<<"$out" || fail "status should say how to open a job's session, got: $out"

# --- report says what jobs did and decided, once
out=$(factory report)
grep -q "OIK-1  merged  #1" <<<"$out" || fail "report should list OIK-1's merge, got: $out"
grep -q "Decided: Chose X" <<<"$out" || fail "report should list what the job decided, got: $out"
grep -qF "1 jobs, \$1.50" <<<"$out" || fail "report should total the jobs and their cost, got: $out"
out=$(factory report)
grep -q "No jobs have finished since you last looked" <<<"$out" || fail "a second report should have nothing new, got: $out"
grep -q "OIK-1  merged" <<<"$(factory report --all)" || fail "report --all should list every job"

# --- start loads the launchd job, and stop drains before it unloads
out=$(factory start)
grep -q "Started the factory" <<<"$out" || fail "start should say it started, got: $out"
[[ -e "$MODES/loaded" ]] || fail "start should load the launchd job"
grep -q "<string>tick</string>" "$FACTORY_PLIST" || fail "the launchd job should run tick"
grep -q "<key>AbandonProcessGroup</key><true/>" "$FACTORY_PLIST" || fail "jobs should outlive the tick that starts them"
grep -q "already running" <<<"$(factory start)" || fail "a second start should say it's already running"

out=$(factory stop)
grep -q "Stopping the factory.*3 jobs.*OIK-" <<<"$out" || fail "stop should say it waits for the running jobs, got: $out"
[[ -e "$MODES/loaded" ]] || fail "stop shouldn't unload while jobs run"
ready OIK-5
tick
[[ "$(started OIK-5)" == 0 ]] || fail "a stopping factory shouldn't start a job"
touch "$MODES/release-all"
gone OIK-2
gone OIK-3
gone OIK-4
tick
[[ ! -e "$MODES/loaded" ]] || fail "the factory should unload once its last job ends"
[[ ! -e "$FACTORY_PLIST" ]] || fail "stopping should remove the launchd job, so it doesn't start at login"
logged "notify|Stopped the factory" || fail "stopping should notify the user"
grep -q "isn't running" <<<"$(factory stop)" || fail "stop on a stopped factory should say so"

# --- stop with nothing running stops at once
fresh
factory start >/dev/null
grep -q "^Stopped the factory" <<<"$(factory stop)" || fail "stop with no jobs should stop at once"
[[ ! -e "$MODES/loaded" ]] || fail "stop with no jobs should unload"

# --- stop --now ends the jobs, and doesn't count it against the feature
fresh
factory start >/dev/null
ready OIK-6
mode OIK-6 hang
tick
for i in $(seq 100); do [[ -s "$MODES/child-OIK-6" ]] && break; sleep 0.05; done
out=$(factory stop --now)
grep -q "Ending 1 jobs: OIK-6" <<<"$out" || fail "stop --now should name the jobs it ends, got: $out"
gone OIK-6
if kill -0 "$(cat "$MODES/child-OIK-6")" 2>/dev/null; then fail "stop --now should end what the job started, too"; fi
[[ ! -e "$MODES/loaded" ]] || fail "stop --now should unload"
[[ "$(tail -1 "$FACTORY_STATE/runs.jsonl" | jq -r .outcome)" == stopped ]] || fail "a job ended by stop --now should be recorded as stopped"
[[ ! -e "$FACTORY_STATE/failures/OIK-6" ]] || fail "stop --now shouldn't count as the feature failing"

# --- a feature stops after two failed jobs, until retry
fresh
ready OIK-7
mode OIK-7 fail
tick
gone OIK-7
tick
gone OIK-7
tick
[[ "$(started OIK-7)" == 2 ]] || fail "a feature should get two jobs before it stops, got $(started OIK-7)"
logged "The last factory job on OIK-7 failed: Reached maximum budget" || fail "a job after a failed one should be told why the last one failed"
[[ -e "$FACTORY_STATE/stopped/OIK-7" ]] || fail "a feature should stop after two failed jobs"
logged "notify|Stopped OIK-7 after 2 failed jobs" || fail "stopping a feature should notify the user"
[[ "$(jq -r 'select(.issue == "OIK-7") | .outcome' "$FACTORY_STATE/runs.jsonl" | tail -1)" == capped ]] || fail "a job that spent its budget should be recorded as capped"
out=$(factory inbox)
grep -q "OIK-7  Reached maximum budget" <<<"$out" || fail "inbox should list the stopped feature and why, got: $out"
factory retry OIK-7 >/dev/null
tick
[[ "$(grep -c "The last factory job on OIK-7 failed" "$STUB_LOG")" == 2 ]] || fail "the first job after a retry should be told why the last one failed"
[[ "$(started OIK-7)" == 3 ]] || fail "retry should let the factory start the feature again"

# A job that ends without a result is a failure too.
fresh
ready OIK-12
mode OIK-12 crash
tick
gone OIK-12
tick
grep -q "without a result: boom" "$FACTORY_STATE/runs.jsonl" || fail "a job with no result should be recorded with its stderr"

# A session that takes another turn after its summary keeps the summary, and the later cost.
fresh
ready OIK-25
mode OIK-25 late
tick
gone OIK-25
tick
run=$(tail -1 "$FACTORY_STATE/runs.jsonl")
[[ "$(jq -r .summary <<<"$run")" == "Built it before the review came back." ]] || fail "a later turn shouldn't lose the job's summary, got: $run"
[[ "$(jq -r '"\(.outcome) \(.cost) \(.error)"' <<<"$run")" == "merged 1.25 null" ]] || fail "a run should take its outcome from the summary and its cost from the last result, got: $run"

# A later turn that fails, and logs no cost, leaves the job's outcome and cost and isn't the feature's failure.
mode OIK-25 late-fail
tick
gone OIK-25
tick
run=$(tail -1 "$FACTORY_STATE/runs.jsonl")
[[ "$(jq -r '"\(.outcome) \(.cost) \(.error)"' <<<"$run")" == "merged 1 Reached maximum budget (\$30)" ]] || fail "a later turn that fails should keep the summary's outcome and the last cost logged, and say why it failed, got: $run"
[[ ! -e "$FACTORY_STATE/failures/OIK-25" ]] || fail "a later turn that fails after the job merged shouldn't count as the feature failing"

# --- a question pauses the feature until the user comments
fresh
ready OIK-8
mode OIK-8 asked
tick
gone OIK-8
tick
tick
[[ "$(started OIK-8)" == 1 ]] || fail "a feature whose job asked a question should wait, got $(started OIK-8) jobs"
logged "notify|OIK-8 asks: Which name?" || fail "a question should notify the user"
out=$(factory inbox)
grep -q "OIK-8  Which name?" <<<"$out" || fail "inbox should list the question, got: $out"
grep -q "Questions: tell a Claude session your answer, or hack/factory retry ID" <<<"$out" || fail "inbox should say how to answer, got: $out"
c="$PLAN_DIR/todo/OIK-8-a-feature/comments"
printf -- '---\nauthor: "Oikade Agent"\ncreated: "2099-01-01T00:00:00Z"\n---\n\nA note.\n' >"$c/2099-01-01T00-00-00Z-oikade-agent.md"
tick
[[ "$(started OIK-8)" == 1 ]] || fail "an agent's comment shouldn't answer the question"
printf -- '---\nauthor: "the user"\ncreated: "2099-01-01T00:00:01Z"\n---\n\nThe short one.\n' >"$c/2099-01-01T00-00-01Z-the-user.md"
tick
[[ "$(started OIK-8)" == 2 ]] || fail "the user's comment, as hack/plan comment writes it, should let the feature go on"

# A comment the user writes by hand, under their own name, answers too.
fresh
ready OIK-28
mode OIK-28 asked
tick
gone OIK-28
tick
mode OIK-28 hang
printf -- '---\nauthor: "Harry"\ncreated: "2099-01-01T00:00:01Z"\n---\n\nThe short one.\n' >"$PLAN_DIR/todo/OIK-28-a-feature/comments/2099-01-01T00-00-01Z-harry.md"
tick
[[ "$(started OIK-28)" == 2 ]] || fail "a comment the user wrote by hand should let the feature go on, got $(started OIK-28) jobs"

# A question or a stop on an issue that has since closed leaves the inbox.
fresh
ready OIK-26
mode OIK-26 asked
tick
gone OIK-26
tick
mkdir -p "$FACTORY_STATE/stopped" "$PLAN_DIR/canceled/OIK-27-gone" "$PLAN_DIR/duplicate/OIK-29"
echo "it failed" >"$FACTORY_STATE/stopped/OIK-27"
echo "it failed" >"$FACTORY_STATE/stopped/OIK-29"
grep -q "OIK-26" <<<"$(factory inbox)" || fail "inbox should list OIK-26's question while it's open"
mkdir -p "$PLAN_DIR/done"
mv "$PLAN_DIR/todo/OIK-26-a-feature" "$PLAN_DIR/done/"
out=$(factory inbox)
grep -q "OIK-2[679]" <<<"$out" && fail "a closed issue's question or stop should leave the inbox, a duplicate's and a bare folder's too, got: $out"
[[ ! -e "$FACTORY_STATE/waiting/OIK-26" && ! -e "$FACTORY_STATE/stopped/OIK-27" && ! -e "$FACTORY_STATE/stopped/OIK-29" ]] || fail "the factory should forget a closed issue's question and stop"

# An answer that comes before the tick notices the question still counts.
fresh
ready OIK-17
mode OIK-17 asked
tick
gone OIK-17
q=$(ls "$PLAN_DIR"/todo/OIK-17-a-feature/comments/)
a=$(($(tr -cd 0-9 <<<"${q:0:20}") + 1))
printf -- '---\nauthor: "Harry"\ncreated: "%s"\n---\n\nThe short one.\n' "$a" >"$PLAN_DIR/todo/OIK-17-a-feature/comments/answer.md"
sleep 1.1
tick
[[ "$(started OIK-17)" == 2 ]] || fail "an answer between the question and the tick that saw it should count, got $(started OIK-17) jobs"

# A comment the user added by hand, with no time, counts once it's newer than the wait.
fresh
ready OIK-18
mode OIK-18 asked
tick
gone OIK-18
tick
mode OIK-18 hang
sleep 1.1
printf 'The short one.\n' >"$PLAN_DIR/todo/OIK-18-a-feature/comments/reply.md"
tick
[[ "$(started OIK-18)" == 2 ]] || fail "a reply with no time should count once it's newer than the wait, got $(started OIK-18) jobs"

# --- a usage limit pauses the factory, and isn't the feature's failure
fresh
ready OIK-9 OIK-10
mode OIK-9 limit
mode OIK-10 hang
FACTORY_JOBS=1 tick
gone OIK-9
FACTORY_JOBS=1 tick
[[ -e "$FACTORY_STATE/paused-until" ]] || fail "a usage limit should pause the factory"
[[ ! -e "$FACTORY_STATE/failures/OIK-9" ]] || fail "a usage limit shouldn't count as the feature failing"
[[ "$(started OIK-10)" == 0 ]] || fail "a paused factory shouldn't start a job"
logged "notify|Paused the factory" || fail "a pause should notify the user"
logged "The last factory job on OIK-9" && fail "a usage limit shouldn't read to the next job as a failure"
grep -q "Paused until" <<<"$(factory status)" || fail "status should say the factory is paused"

# --- a spent day's budget starts nothing
fresh
mkdir -p "$FACTORY_STATE"
jq -cn --arg t "$(date -u +%Y-%m-%dT%H:%M:%SZ)" '{job: "j", issue: "OIK-1", ended: $t, cost: 300, outcome: "merged", prs: [], summary: "", decisions: [], questions: [], unverified: []}' >"$FACTORY_STATE/runs.jsonl"
ready OIK-11
tick
[[ "$(started OIK-11)" == 0 ]] || fail "a spent budget should start nothing"
grep -q "budget of \$300 has no room" <<<"$(factory inbox)" || fail "inbox should say the budget is spent"

# Each running job counts at its whole budget, so $50 left is room for one $30 job.
fresh
mkdir -p "$FACTORY_STATE"
jq -cn --arg t "$(date -u +%Y-%m-%dT%H:%M:%SZ)" '{job: "j", issue: "OIK-1", ended: $t, cost: 250, outcome: "merged", prs: [], summary: "", decisions: [], questions: [], unverified: []}' >"$FACTORY_STATE/runs.jsonl"
ready OIK-11 OIK-19
mode OIK-11 hang
mode OIK-19 hang
tick
[[ "$(started OIK-11)$(started OIK-19)" == 10 ]] || fail "\$50 left should start one \$30 job, got $(started OIK-11) and $(started OIK-19)"

# --- inbox lists designs and ideas, and a new one notifies
fresh
mkdir -p "$PLAN_DIR/design-review/OIK-20-a-design" "$PLAN_DIR/triage/OIK-21-an-idea"
printf -- '---\ntitle: "A design"\n---\n' >"$PLAN_DIR/design-review/OIK-20-a-design/issue.md"
out=$(factory inbox)
grep -q "OIK-20  A design" <<<"$out" || fail "inbox should list designs in Design Review, got: $out"
grep -q "Ideas in Triage: 1" <<<"$out" || fail "inbox should count ideas, got: $out"
tick
logged "notify|" && fail "the first tick shouldn't notify about what was already waiting"
mkdir -p "$PLAN_DIR/design-review/OIK-22-another"
printf -- '---\ntitle: "Another"\n---\n' >"$PLAN_DIR/design-review/OIK-22-another/issue.md"
tick
logged "notify|1 new for you: design OIK-22" || fail "a new design should notify the user"
rm -rf "$PLAN_DIR/design-review" "$PLAN_DIR/triage"
grep -q "Nothing is waiting on you" <<<"$(factory inbox)" || fail "an empty inbox should say so"

# --- a reused PID isn't the job
fresh
ready OIK-15
mode OIK-15 hang
mkdir -p "$FACTORY_STATE/jobs"
jq -n --argjson pid $$ '{job: "old-OIK-15", issue: "OIK-15", kind: "work", pid: $pid, session: "a-session-long-gone", started: "2026-01-01T00:00:00Z"}' >"$FACTORY_STATE/jobs/old-OIK-15.json"
tick
[[ "$(started OIK-15)" == 1 ]] || fail "a job whose PID now runs something else shouldn't count as running"

# --- a job's claim is released when it leaves it behind, and never another session's
fresh
git init -q --bare "$tmp/origin.git"
rm -rf "$tmp/wtgit"
git init -q "$tmp/wtgit"
git -C "$tmp/wtgit" commit -q --allow-empty -m start
git -C "$tmp/wtgit" remote add origin "$tmp/origin.git"
git -C "$tmp/wtgit" push -q origin HEAD:refs/heads/main
git -C "$tmp/wtgit" push -q origin "$(git -C "$tmp/wtgit" commit-tree "HEAD^{tree}" -p HEAD -m "chore: claim OIK-16" -m "other 1 2000-01-01T00:00:00Z 2"):refs/heads/claim/OIK-16"
ready OIK-14 OIK-16
mode OIK-14 claim
mode OIK-16 nothing
FACTORY_WORKTREE="$tmp/wtgit" tick
gone OIK-14
gone OIK-16
FACTORY_WORKTREE="$tmp/wtgit" tick
logged "plan|release OIK-14" || fail "a claim the job took and left should be released"
logged "plan|release OIK-16" && fail "another session's claim should never be released"

# stop --now releases the claim the job holds.
fresh
ready OIK-23
mode OIK-23 claim-hang
FACTORY_WORKTREE="$tmp/wtgit" tick
for i in $(seq 100); do [[ -s "$MODES/child-OIK-23" ]] && break; sleep 0.05; done
FACTORY_WORKTREE="$tmp/wtgit" factory stop --now >/dev/null
logged "plan|release OIK-23" || fail "stop --now should release the claim the job holds"

# --- stop with jobs a hand-run tick started, and no launchd job, doesn't wait for a tick
fresh
ready OIK-24
mode OIK-24 hang
tick
out=$(factory stop)
grep -q "isn't running, but 1 jobs" <<<"$out" || fail "stop with no launchd job should say the jobs finish on their own, got: $out"
[[ ! -e "$FACTORY_STATE/stopping" ]] || fail "stop with no launchd job shouldn't wait for a tick that never comes"

# --- stream follows a job as it works, and says how it ended
fresh
ready OIK-30
mode OIK-30 stream
tick
within 5 grep -q "Reading the issue" "$FACTORY_STATE"/logs/*-OIK-30.out || fail "the job should log as it goes"
FACTORY_POLL=0.1 factory stream >"$tmp/stream" &
spid=$!
within 5 streamed "OIK-30    Bash  Run the tests" || fail "stream should show what a running job has done, got: $(cat "$tmp/stream")"
streamed "OIK-30    Started " || fail "stream should name each job it follows, got: $(cat "$tmp/stream")"
streamed "claude --resume" || fail "stream should say how to open a job's session, got: $(cat "$tmp/stream")"
streamed "OIK-30    Reading the issue." || fail "stream should show what a job says, got: $(cat "$tmp/stream")"
touch "$MODES/release-OIK-30"
within 10 stream_ended || fail "stream should end once a factory that isn't running has no job left"
out=$(cat "$tmp/stream")
grep -qF "OIK-30    Edit  cmd/x.go" <<<"$out" || fail "stream should show a job's tool calls as they come, with paths in its worktree, got: $out"
grep -qF "OIK-30    The test needs a fake clock." <<<"$out" || fail "stream should show a note a job makes between tool calls, got: $out"
[[ "$(grep -c "^OIK-30    $" <<<"$out")" == 0 ]] || fail "stream shouldn't print an empty thinking block, got: $out"
grep -qF "OIK-30    Failed: Exit code 1 FAIL" <<<"$out" || fail "stream should show a call that failed, got: $out"
grep -q "StructuredOutput" <<<"$out" && fail "stream shouldn't show the job's summary as a tool call, got: $out"
grep -qF "OIK-30    Ended: merged #4, \$2.00" <<<"$out" || fail "stream should say how a job ended, got: $out"
grep -qF "OIK-30    Built the stream." <<<"$out" || fail "stream should show a job's summary, got: $out"
grep -qF "OIK-30    Asked: Which width?" <<<"$out" || fail "stream should show what a job asked, got: $out"
grep -q "The factory is stopped, and its last job has ended" <<<"$out" || fail "stream should say why it stopped following, got: $out"
grep -q "OIK-30  merged  #4" <<<"$(factory report)" || fail "report should read the result at the end of a job's stream"

# With nothing running and nothing to come, there's nothing to follow.
fresh
out=$(factory stream)
grep -q "nothing to follow" <<<"$out" || fail "stream on a stopped factory should say there's nothing to follow, got: $out"

# --- stream waits for the next tick, follows the jobs it starts, and passes on what the tick says
fresh
factory start >/dev/null
date -u +%Y-%m-%dT%H:%M:%SZ >"$FACTORY_STATE/last-tick"
FACTORY_POLL=0.1 factory stream OIK-31 >"$tmp/stream" &
spid=$!
within 5 streamed "No job on OIK-31 is running. The next tick is at about" || fail "an idle stream should say when the next tick is, got: $(cat "$tmp/stream")"
ready OIK-31 OIK-32
mode OIK-31 stream
mode OIK-32 stream
tick
within 5 streamed "OIK-31    Reading the issue." || fail "stream should follow a job a tick starts, got: $(cat "$tmp/stream")"
printf '%s\n' "Started a job on OIK-99 (session s)" "OIK-32 asks: Which name?" "OIK-31 asks: Which width?" \
	"Paused the factory for 30 min: OIK-9's job hit a usage limit" >>"$FACTORY_STATE/tick.log"
within 5 streamed "factory   Paused the factory for 30 min" || fail "stream should pass on what a tick says about the factory, got: $(cat "$tmp/stream")"
streamed "factory   OIK-31 asks: Which width?" || fail "stream OIK-31 should pass on what a tick says about OIK-31, got: $(cat "$tmp/stream")"
streamed "OIK-99" && fail "stream should leave out a tick's line for a job it shows itself"
touch "$MODES/release-OIK-31"
within 10 streamed "OIK-31    Ended: merged" || fail "stream should say how the job ended, got: $(cat "$tmp/stream")"
streamed "OIK-32" && fail "stream OIK-31 should follow only OIK-31's jobs, got: $(cat "$tmp/stream")"
stream_ended && fail "stream should keep following a running factory after its jobs end"
touch "$MODES/release-OIK-32"
gone OIK-32
factory stop >/dev/null
within 5 stream_ended || fail "stream should end once the factory stops"
streamed "The factory is stopped" || fail "stream should say the factory stopped, got: $(cat "$tmp/stream")"

# stop --now ends a job stream follows, which says so.
fresh
factory start >/dev/null
ready OIK-33
mode OIK-33 stream
tick
FACTORY_POLL=0.1 factory stream >"$tmp/stream" &
spid=$!
within 5 streamed "OIK-33    Bash  Run the tests" || fail "stream should follow OIK-33, got: $(cat "$tmp/stream")"
factory stop --now >/dev/null
within 10 stream_ended || fail "stream should end once stop --now stops the factory"
streamed "OIK-33    Ended: stopped" || fail "stream should say stop --now ended the job, got: $(cat "$tmp/stream")"
streamed "OIK-33    Error: ended by hack/factory stop --now" || fail "stream should say who ended the job, got: $(cat "$tmp/stream")"

# --- a red main holds builds, and a job on the Bug the factory files fixes it
fresh
ready OIK-40
mode OIK-40 hang
mode OIK-90 hang
runs Tests 101:failure 100:success
runs Fuzz 201:success
tick
[[ "$(started OIK-40)" == 0 ]] || fail "a red main should hold builds"
[[ "$(started OIK-90)" == 1 ]] || fail "a red main should start a job on the Bug filed for it, got $(started OIK-90)"
logged "plan|issue Main is red on Tests " || fail "a red main should get a Bug, got: $(grep '^plan|issue' "$STUB_LOG")"
logged " --state Todo --label Bug" || fail "main's Bug should be in Todo, labelled Bug"
grep -qF -- "- Tests failed on abc1234: https://github.com/o/r/actions/runs/101" "$MODES/issue-body" ||
	fail "main's Bug should name the red run, got: $(cat "$MODES/issue-body")"
logged "/work OIK-90 --factory fix main" || fail "the job on main's Bug should be a fix of main"
grep -qF "Started a job on OIK-90 to fix main, which is red on Tests" "$tmp/out" || fail "the tick should say why it started a fix, got: $(cat "$tmp/out")"
grep -q "OIK-90 fixing main  started" <<<"$(factory status)" || fail "status should say a job is fixing main"
grep -q "Main is red on Tests, so the factory builds nothing" <<<"$(factory status)" || fail "status should say main is red"
tick
[[ "$(grep -c '^plan|issue' "$STUB_LOG")" == 1 ]] || fail "a red main should get one Bug, got $(grep -c '^plan|issue' "$STUB_LOG")"
[[ "$(started OIK-90)" == 1 ]] || fail "one job at a time should fix main, got $(started OIK-90)"
# A workflow that turns red meanwhile is noted on the Bug.
runs Lint 301:failure
tick
logged "plan|note OIK-90 Main is red on more: Lint failed on abc1234: https://github.com/o/r/actions/runs/301." ||
	fail "a run that turns red while the Bug is open should be noted on it, got: $(grep '^plan|note' "$STUB_LOG")"
[[ "$(grep -c '^plan|issue' "$STUB_LOG")" == 1 ]] || fail "a run that turns red while the Bug is open shouldn't file another"
# Its job's merge marks the Bug Done before the job ends.
mkdir -p "$PLAN_DIR/done"
mv "$PLAN_DIR/todo/OIK-90-main-is-red" "$PLAN_DIR/done/"
tick
[[ "$(grep -c '^plan|issue' "$STUB_LOG")$(started OIK-90)" == 11 ]] || fail "a fix job that outlives its Bug should get no second Bug or job beside it"
# Once the fix merges, the factory waits for main's next runs.
runs Tests 102:running 101:failure
runs Lint 302:running 301:failure
release OIK-90
tick
[[ "$(started OIK-90)$(started OIK-40)" == 10 ]] || fail "main's next runs should be waited for, got $(started OIK-90) fixes and $(started OIK-40) builds"
grep -q "Main was red on Tests and Lint, and its next run hasn't finished" <<<"$(factory status)" ||
	fail "status should say main's next runs haven't finished, got: $(factory status)"
runs Tests 102:success 101:failure
runs Lint 302:success 301:failure
tick
[[ "$(started OIK-40)" == 1 ]] || fail "a green main should build again"
[[ ! -e "$FACTORY_STATE/main-red" && ! -e "$FACTORY_STATE/main-fix" ]] || fail "a green main should forget the red one"
grep -q "OIK-90 fixing main  merged" <<<"$(factory report)" || fail "report should say a job fixed main"

# A job that leaves main red isn't started again on the same runs, even once
# its Bug is closed: main waits on the user.
fresh
tick
ready OIK-40
mode OIK-90 nothing
runs Tests 101:failure
tick
gone OIK-90
mkdir -p "$PLAN_DIR/canceled"
mv "$PLAN_DIR/todo/OIK-90-main-is-red" "$PLAN_DIR/canceled/"
tick
[[ "$(started OIK-90)$(started OIK-40)" == 10 ]] || fail "main red on runs a job has ended on should wait, got $(started OIK-90) fixes and $(started OIK-40) builds"
[[ "$(grep -c '^plan|issue' "$STUB_LOG")" == 1 ]] || fail "runs a job has ended on shouldn't get another Bug"
logged "notify|1 new for you: main is red" || fail "main red with no job fixing it should notify the user"
out=$(factory inbox)
grep -qF "Tests  failed on abc1234: https://github.com/o/r/actions/runs/101" <<<"$out" || fail "inbox should list main's red runs, got: $out"
# A new red run gets a new Bug, as the last one is closed.
echo OIK-91 >"$MODES/issue-id"
mode OIK-91 nothing
runs Tests 102:failure 101:failure
tick
[[ "$(started OIK-91)" == 1 ]] || fail "a new red run should start another fix, got $(started OIK-91)"
grep -q "main is red" "$FACTORY_STATE/inbox" && fail "a red main a job is fixing shouldn't wait on the user"
gone OIK-91
# A third fix job is the last until main is green or the user retries.
runs Tests 103:failure 102:failure
tick
gone OIK-91
runs Tests 104:failure 103:failure
tick
[[ "$(started OIK-91)" == 2 ]] || fail "main should get 3 fix jobs before it waits on the user, got $(started OIK-91) on OIK-91"
[[ -e "$FACTORY_STATE/main-stuck" ]] || fail "main should wait on the user after 3 fix jobs"
factory retry main >/dev/null
tick
[[ "$(started OIK-91)" == 3 ]] || fail "retry main should let the factory fix main again, got $(started OIK-91)"

# Failed fix jobs that stop main's Bug leave main waiting on the user, until
# retry main.
fresh
mode OIK-90 fail
runs Tests 101:failure
tick
gone OIK-90
tick
gone OIK-90
tick
[[ "$(started OIK-90)" == 2 ]] || fail "a failed fix of main should be tried once more, got $(started OIK-90)"
[[ -e "$FACTORY_STATE/stopped/OIK-90" ]] || fail "two failed fixes should stop main's Bug"
[[ -e "$FACTORY_STATE/main-stuck" ]] || fail "main should wait on the user once failed jobs stop its Bug"
grep -q "Main is red, and the factory has stopped fixing it" <<<"$(factory inbox)" || fail "inbox should say main waits on the user, got: $(factory inbox)"
factory retry main >/dev/null
[[ ! -e "$FACTORY_STATE/stopped/OIK-90" ]] || fail "retry main should clear its Bug's stop"
tick
[[ "$(started OIK-90)" == 3 ]] || fail "retry main should let the factory fix main again, got $(started OIK-90)"

# A Bug closed as a duplicate is closed, so a new red run gets a new one.
fresh
mode OIK-90 nothing
runs Tests 101:failure
tick
gone OIK-90
mkdir -p "$PLAN_DIR/duplicate"
mv "$PLAN_DIR/todo/OIK-90-main-is-red" "$PLAN_DIR/duplicate/"
echo OIK-91 >"$MODES/issue-id"
mode OIK-91 nothing
runs Tests 102:failure 101:failure
tick
[[ "$(started OIK-90)$(started OIK-91)" == 11 ]] || fail "a new red run should get a new Bug once the last is a duplicate, got $(started OIK-90) on OIK-90 and $(started OIK-91) on OIK-91"

# A fix job that ends after the tick has recorded the finished ones still
# counts, so no second fix starts beside it.
fresh
mode OIK-90 hang
runs Tests 101:failure
tick
echo OIK-90 >"$MODES/sync-release"
tick
[[ "$(started OIK-90)" == 1 ]] || fail "a fix of main that ends during a tick should still count, got $(started OIK-90)"

# Main's Bug is cancelled once main is green and no job is on it, unless a job
# has made it a flake's Bug.
fresh
mode OIK-90 hang
runs Tests 101:failure
tick
runs Tests 102:success 101:failure
tick
logged "plan|state OIK-90" && fail "main's Bug shouldn't be cancelled under the job on it"
release OIK-90
tick
logged "plan|state OIK-90 Canceled" || fail "main's Bug should be cancelled once main is green and no job is on it"
logged "plan|note OIK-90 Main is green again" || fail "main's Bug should say why the factory cancelled it"
[[ ! -e "$FACTORY_STATE/main-fix" ]] || fail "a green main should forget its Bug once it's settled"
fresh
mode OIK-90 nothing
runs Tests 101:failure
tick
gone OIK-90
printf -- '---\ntitle: "Tests flake"\n---\n' >"$PLAN_DIR/todo/OIK-90-main-is-red/issue.md"
runs Tests 101:success:2
tick
logged "plan|state OIK-90" && fail "a Bug a job made a flake's shouldn't be cancelled"
[[ ! -e "$FACTORY_STATE/main-fix" ]] || fail "a green main should forget a flake's Bug"
fresh
mode OIK-90 nothing
runs Tests 101:failure
tick
gone OIK-90
pr 60 "Plan: OIK-90" work/OIK-90 MERGEABLE h60 "Tests/Run on Ubuntu:RUNNING"
runs Tests 101:success:2
tick
logged "plan|state OIK-90" && fail "a Bug with a fix's PR open shouldn't be cancelled"
[[ ! -e "$FACTORY_STATE/main-fix" ]] || fail "a green main should forget a Bug with a PR"
fresh
mode OIK-90 asked
runs Tests 101:failure
tick
gone OIK-90
runs Tests 101:success:2
tick
logged "plan|state OIK-90" && fail "a Bug whose question waits on the user shouldn't be cancelled"

# Whether main waits on the user stays true while no slot is free.
fresh
ready OIK-40
mode OIK-40 hang
mode OIK-90 nothing
FACTORY_JOBS=2 tick
runs Tests 101:failure
FACTORY_JOBS=2 tick
gone OIK-90
FACTORY_JOBS=1 tick
[[ -e "$FACTORY_STATE/main-stuck" ]] || fail "main should wait on the user once a fix has ended on its runs, with no slot free"
runs Tests 102:failure 101:failure
FACTORY_JOBS=1 tick
[[ ! -e "$FACTORY_STATE/main-stuck" ]] || fail "a new red run should take main off the user's list, with no slot free"
[[ "$(started OIK-90)" == 1 ]] || fail "no fix should start with no slot free, got $(started OIK-90)"
logged "plan|note OIK-90 Main is red on more: Tests failed on abc1234: https://github.com/o/r/actions/runs/102." ||
	fail "a new red run should be noted on the Bug with no slot free"

# A rerun of a red run holds builds while it runs, and a fix starts again if it fails.
fresh
ready OIK-40
mode OIK-40 hang
mode OIK-90 nothing
runs Tests 101:failure 100:success
tick
gone OIK-90
runs Tests 101:running:2 100:success
tick
[[ "$(started OIK-40)" == 0 ]] || fail "a rerun of a red run should hold builds while it runs"
grep -q "Main was red on Tests, and its next run hasn't finished" <<<"$(factory status)" || fail "status should say main's rerun hasn't finished, got: $(factory status)"
runs Tests 101:failure:2 100:success
tick
[[ "$(started OIK-90)$(started OIK-40)" == 20 ]] || fail "a rerun that fails should start another fix, got $(started OIK-90) fixes and $(started OIK-40) builds"

# Runs that were all cancelled keep main as the last tick saw it.
fresh
ready OIK-40
mode OIK-40 hang
mode OIK-90 nothing
runs Tests 101:failure
tick
runs Tests 102:cancelled
runs Fuzz 202:cancelled
tick
[[ "$(started OIK-40)" == 0 ]] || fail "runs that were all cancelled shouldn't turn main green"
grep -q "^Tests	red" "$FACTORY_STATE/main-red" 2>/dev/null || fail "runs that were all cancelled should keep main red, got: $(cat "$FACTORY_STATE/main-red" 2>/dev/null)"
grep -q "^Fuzz" "$FACTORY_STATE/main-red" && fail "a workflow with only cancelled runs that was never red shouldn't be red"

# stream says why no job runs while main is red.
fresh
factory start >/dev/null
date -u +%Y-%m-%dT%H:%M:%SZ >"$FACTORY_STATE/last-tick"
printf 'Tests\tred\t101\thttps://github.com/o/r/actions/runs/101\tabc1234\n' >"$FACTORY_STATE/main-red"
FACTORY_POLL=0.1 factory stream OIK-40 >"$tmp/stream" &
spid=$!
within 5 streamed "factory   Main is red on Tests, so the factory builds nothing" || fail "stream should say main is red, got: $(cat "$tmp/stream")"
factory stop >/dev/null
within 5 stream_ended || fail "stream should end once the factory stops"

# --- a red or conflicting PR nobody is on gets a fix, before any build
fresh
ready OIK-41 OIK-45
for i in 41 42 43 44 45 46 47; do mode "OIK-$i" hang; done
pr 50 "Plan: part of OIK-41, step 1" work/OIK41-step1 MERGEABLE h50 "Tests/Run on Ubuntu:FAILURE" "Lint/Lint:SUCCESS"
pr 51 "Plan: OIK-42" work/OIK-42 CONFLICTING h51
pr 52 "Plan: part of OIK-43, step 2" work/OIK43-step2 MERGEABLE h52 "Review gate/Approved by the owner:FAILURE" "Tests/Run on Ubuntu:SUCCESS"
pr 53 "Plan: part of OIK-44, step 1" work/OIK44-step1 MERGEABLE h53 "Tests/Run on Ubuntu:FAILURE"
pr 54 "Plan: part of OIK-41, step 2" work/OIK41-step2 MERGEABLE h54 "Tests/Run on Ubuntu:FAILURE"
pr 55 "Plan: OIK-46" work/OIK-46 MERGEABLE h55 "Tests/Run on Ubuntu:FAILURE"
jq '.isDraft = true' "$MODES/pr-55.json" >"$MODES/draft" && mv "$MODES/draft" "$MODES/pr-55.json"
pr 56 "Plan: OIK-47" fix-by-hand MERGEABLE h56 "Tests/Run on Ubuntu:FAILURE"
echo '[{"ref": "refs/heads/claim/OIK-44"}]' >"$MODES/claims"
tick
logged "/work OIK-41 --factory fix #50" || fail "a red PR should get a fix"
logged "/work OIK-42 --factory fix #51" || fail "a PR that conflicts with its base should get a fix"
grep -qF "Started a job on OIK-41 to fix #50, which fails Tests / Run on Ubuntu" "$tmp/out" || fail "the tick should say what's red, got: $(cat "$tmp/out")"
grep -qF "Started a job on OIK-42 to fix #51, which conflicts with its base" "$tmp/out" || fail "the tick should say what conflicts, got: $(cat "$tmp/out")"
[[ "$(started OIK-41)" == 1 ]] || fail "two red PRs on one feature should get one job, got $(started OIK-41)"
[[ "$(started OIK-43)" == 0 ]] || fail "a PR waiting for the user's review isn't red"
[[ "$(started OIK-44)" == 0 ]] || fail "a PR whose feature someone has claimed should be left to them"
[[ "$(started OIK-46)" == 0 ]] || fail "a draft PR should be left alone"
[[ "$(started OIK-47)" == 0 ]] || fail "a PR that isn't a step's should be left alone"
[[ "$(started OIK-45)" == 1 ]] || fail "the slot the fixes leave should go to a build"
# A PR still red on a head a fix ended on stops its feature, until retry.
release OIK-42
tick
[[ "$(started OIK-42)" == 1 ]] || fail "a PR head a fix has ended on shouldn't get another, got $(started OIK-42)"
grep -qF "PR #51 is still red on h51, which a fix job has ended on: it conflicts with its base" "$FACTORY_STATE/stopped/OIK-42" 2>/dev/null ||
	fail "a PR still red on a head a fix ended on should stop its feature"
logged "notify|Stopped OIK-42: PR #51 is still red on h51" || fail "the user should hear that a PR's feature stopped"
grep -q "OIK-42 fixing #51  merged" <<<"$(factory report)" || fail "report should say which PR a job fixed"
factory retry OIK-42 >/dev/null
pr 51 "Plan: OIK-42" work/OIK-42 CONFLICTING h51b
tick
[[ "$(started OIK-42)" == 2 ]] || fail "retry should let the factory fix the PR again, got $(started OIK-42)"

# A PR still red after 3 fix jobs stops its feature, until retry, though its
# checks ran between them.
fresh
mode OIK-41 merged
for h in h1 h2 h3 h4; do
	pr 50 "Plan: part of OIK-41, step 1" work/OIK41-step1 UNKNOWN "$h" "Tests/Run on Ubuntu:RUNNING"
	tick
	pr 50 "Plan: part of OIK-41, step 1" work/OIK41-step1 MERGEABLE "$h" "Tests/Run on Ubuntu:FAILURE"
	tick
	gone OIK-41
done
[[ "$(started OIK-41)" == 3 ]] || fail "a PR should get 3 fix jobs, got $(started OIK-41)"
grep -q "PR #50 is still red after 3 fix jobs" "$FACTORY_STATE/stopped/OIK-41" 2>/dev/null || fail "a PR still red after 3 fixes should stop its feature"
factory retry OIK-41 >/dev/null
tick
[[ "$(started OIK-41)" == 4 ]] || fail "retry should let the factory fix the PR again, got $(started OIK-41)"

# A rerun that fails on a head a fix ended on gets no other fix, but stops
# the feature, and a PR that's green, but for the user's review, forgets its
# fixes and that stop.
fresh
mode OIK-41 merged
pr 50 "Plan: part of OIK-41, step 1" work/OIK41-step1 MERGEABLE h1 "Tests/Run on Ubuntu:FAILURE"
tick
gone OIK-41
pr 50 "Plan: part of OIK-41, step 1" work/OIK41-step1 MERGEABLE h1 "Tests/Run on Ubuntu:RUNNING"
tick
[[ -s "$FACTORY_STATE/fixes/OIK-41-50" ]] || fail "a PR's fixes should count while its checks run"
pr 50 "Plan: part of OIK-41, step 1" work/OIK41-step1 MERGEABLE h1 "Tests/Run on Ubuntu:FAILURE"
tick
[[ "$(started OIK-41)" == 1 ]] || fail "a rerun that fails on a head a fix ended on shouldn't get another fix, got $(started OIK-41)"
[[ -e "$FACTORY_STATE/stopped/OIK-41" ]] || fail "a rerun that fails on a head a fix ended on should stop the feature"
pr 50 "Plan: part of OIK-41, step 1" work/OIK41-step1 MERGEABLE h1 "Tests/Run on Ubuntu:SUCCESS" "Review gate/Approved by the owner:FAILURE"
FACTORY_JOBS=0 tick
[[ ! -e "$FACTORY_STATE/fixes/OIK-41-50" ]] || fail "a green PR should forget its fixes, slot or not"
[[ ! -e "$FACTORY_STATE/stopped/OIK-41" ]] || fail "a green PR should end the stop it caused"

# A PR fix job that ends during a tick still counts, so no second fix starts
# on the same head.
fresh
pr 50 "Plan: part of OIK-41, step 1" work/OIK41-step1 MERGEABLE h50 "Tests/Run on Ubuntu:FAILURE"
mode OIK-41 hang
tick
echo OIK-41 >"$MODES/sync-release"
tick
[[ "$(started OIK-41)" == 1 ]] || fail "a PR fix that ends during a tick should still count, got $(started OIK-41)"

# A fix job that stop --now ends, or that hits a usage limit, doesn't count.
fresh
pr 50 "Plan: part of OIK-41, step 1" work/OIK41-step1 MERGEABLE h50 "Tests/Run on Ubuntu:FAILURE"
pr 51 "Plan: part of OIK-42, step 1" work/OIK42-step1 MERGEABLE h51 "Tests/Run on Ubuntu:FAILURE"
mode OIK-41 hang
mode OIK-42 limit
tick
gone OIK-42
for i in $(seq 100); do [[ -s "$MODES/child-OIK-41" ]] && break; sleep 0.05; done
factory stop --now >/dev/null
[[ ! -s "$FACTORY_STATE/fixes/OIK-41-50" ]] || fail "a fix job stop --now ends shouldn't count toward the cap"
[[ ! -s "$FACTORY_STATE/fixes/OIK-42-51" ]] || fail "a fix job that hits a usage limit shouldn't count toward the cap"

# A job fixing a PR takes no claim, so it gives back only one hack/plan merge left.
fresh
pr 50 "Plan: part of OIK-48, step 1" work/OIK48-step1 MERGEABLE h50 "Tests/Run on Ubuntu:FAILURE"
pr 51 "Plan: part of OIK-49, step 1" work/OIK49-step1 MERGEABLE h51 "Tests/Run on Ubuntu:FAILURE"
mode OIK-48 claim
mode OIK-49 merge-claim
FACTORY_WORKTREE="$tmp/wtgit" tick
gone OIK-48
gone OIK-49
FACTORY_WORKTREE="$tmp/wtgit" tick
logged "plan|release OIK-48" && fail "a fix job's end shouldn't release a claim someone else took"
logged "plan|release OIK-49" || fail "a fix job's end should release a claim hack/plan merge left"
# A merge still running gives its claim back itself, but a PID something else
# has taken since isn't the merge.
mkdir -p "$tmp/merging/hack"
printf '#!/usr/bin/env bash\ntrap '"'"'kill $! 2>/dev/null; exit 0'"'"' TERM\nsleep 600 &\nwait\n' >"$tmp/merging/hack/plan"
chmod +x "$tmp/merging/hack/plan"
"$tmp/merging/hack/plan" merge OIK-57 50 &
merge_pid=$!
fresh
pr 50 "Plan: part of OIK-57, step 1" work/OIK57-step1 MERGEABLE h50 "Tests/Run on Ubuntu:FAILURE"
mode OIK-57 merge-live
MERGE_PID=$merge_pid FACTORY_WORKTREE="$tmp/wtgit" tick
gone OIK-57
FACTORY_WORKTREE="$tmp/wtgit" tick
logged "plan|release OIK-57" && fail "a job's end shouldn't release the claim of a merge that's still running"
kill "$merge_pid"
fresh
pr 50 "Plan: part of OIK-62, step 1" work/OIK62-step1 MERGEABLE h50 "Tests/Run on Ubuntu:FAILURE"
mode OIK-62 merge-live
FACTORY_WORKTREE="$tmp/wtgit" tick
gone OIK-62
FACTORY_WORKTREE="$tmp/wtgit" tick
logged "plan|release OIK-62" || fail "a job's end should release a merge's claim whose PID something else has taken"

# A failed fix is tried again, and the feature stops after two.
fresh
pr 50 "Plan: part of OIK-41, step 1" work/OIK41-step1 MERGEABLE h50 "Tests/Run on Ubuntu:FAILURE"
mode OIK-41 fail
tick
gone OIK-41
tick
gone OIK-41
tick
[[ "$(started OIK-41)" == 2 ]] || fail "a failed fix should be tried once more, got $(started OIK-41)"
[[ -e "$FACTORY_STATE/stopped/OIK-41" ]] || fail "a feature whose fixes fail twice should stop"

# A red main holds PR fixes too, since their checks run on main's code.
fresh
pr 50 "Plan: part of OIK-41, step 1" work/OIK41-step1 MERGEABLE h50 "Tests/Run on Ubuntu:FAILURE"
mode OIK-41 hang
mode OIK-90 hang
runs Lint 301:failure
tick
[[ "$(started OIK-41)" == 0 ]] || fail "a red main should hold PR fixes"
[[ "$(started OIK-90)" == 1 ]] || fail "a red main should be fixed first"

# A PR whose feature was cancelled or taken back to Design Review gets no fix.
fresh
mkdir -p "$PLAN_DIR/canceled/OIK-58-a-feature" "$PLAN_DIR/design-review/OIK-59-a-feature"
pr 50 "Plan: part of OIK-58, step 1" work/OIK58-step1 MERGEABLE h50 "Tests/Run on Ubuntu:FAILURE"
pr 51 "Plan: OIK-60, part of OIK-59" work/OIK-60 CONFLICTING h51
tick
[[ "$(started OIK-58)$(started OIK-59)" == 00 ]] || fail "a PR whose feature may not be built should get no fix, got $(started OIK-58) on OIK-58 and $(started OIK-59) on OIK-59"

# Claims that can't be read start no fix.
fresh
pr 50 "Plan: part of OIK-41, step 1" work/OIK41-step1 MERGEABLE h50 "Tests/Run on Ubuntu:FAILURE"
mode OIK-41 hang
echo 'not json' >"$MODES/claims"
tick
[[ "$(started OIK-41)" == 0 ]] || fail "claims that can't be read should start no fix"
grep -q "Could not read the claims" "$tmp/out" || fail "the tick should say it couldn't read the claims"

# --- an approved design with no steps gets them before it's built
fresh
issue todo OIK-70 "$APPROVED"
issue todo OIK-71 "$APPROVED"
printf '\n## Steps\n\n- [ ] One: it. Acceptance: it works (unit)\n' >>"$PLAN_DIR/todo/OIK-71-an-issue/issue.md"
issue todo OIK-72
issue todo OIK-73 "$APPROVED"
issue todo OIK-74 'parent: "OIK-73"'
ready OIK-70 OIK-71 OIK-72 OIK-73
mode OIK-70 steps
for i in 71 72 73; do mode "OIK-$i" hang; done
FACTORY_JOBS=4 tick
logged "/design OIK-70 --factory steps" || fail "an approved design with no steps should get a job that writes them"
logged "/work OIK-70" && fail "an approved design with no steps shouldn't be built yet"
grep -qF "Started a job on OIK-70 to write its steps, as the user approved its design" "$tmp/out" || fail "the tick should say why it started a design job, got: $(cat "$tmp/out")"
logged "/work OIK-71 --factory" || fail "an approved design with steps should be built"
logged "/work OIK-72 --factory" || fail "a feature that never needed a design is its own step, and should be built"
logged "/work OIK-73 --factory" || fail "an approved design whose steps are sub-issues should be built"
gone OIK-70
FACTORY_JOBS=4 tick
logged "/work OIK-70 --factory" || fail "once its steps are written, the feature should be built"
grep -q "OIK-70 writing steps  planned" <<<"$(factory report)" || fail "report should say a job wrote a design's steps"
# A steps job that writes none failed, and stops the feature after two.
fresh
issue todo OIK-70 "$APPROVED"
ready OIK-70
mode OIK-70 planned
tick
gone OIK-70
tick
gone OIK-70
tick
[[ "$(started OIK-70)" == 2 ]] || fail "a steps job that writes none should be tried once more, got $(started OIK-70)"
grep -q "left OIK-70's approved design with no steps" "$FACTORY_STATE/stopped/OIK-70" 2>/dev/null || fail "a feature whose steps jobs write none should stop, saying why"

# --- the user's comment on a design gets a revision and a reply
fresh
for i in 75 76 77 78; do issue design-review "OIK-$i"; done
comment OIK-75 "Oikade Agent" 2026-12-01T00:00:00Z
comment OIK-75 "the user" 2026-12-02T00:00:00Z
comment OIK-76 "the user" 2026-12-01T00:00:00Z
comment OIK-76 "Oikade Agent" 2026-12-02T00:00:00Z
comment OIK-77 "Oikade Agent" 2026-12-01T00:00:00Z
comment OIK-78 "Oikade Agent" 2026-12-01T00:00:00Z
comment OIK-78 "Harry" 2026-12-03T00:00:00Z
mode OIK-75 reply
mode OIK-78 hang
tick
logged "/design OIK-75 --factory revise" || fail "the user's comment on a design should get a job that revises it"
grep -qF "Started a job on OIK-75 to revise its design, as the user commented on it" "$tmp/out" || fail "the tick should say why it revises a design, got: $(cat "$tmp/out")"
logged "/design OIK-78 --factory revise" || fail "a comment the user wrote by hand should get a revision too"
[[ "$(started OIK-76)$(started OIK-77)" == 00 ]] || fail "a design an agent has replied on since, or nobody else commented on, shouldn't be revised"
grep -q "OIK-78 revising its design  started" <<<"$(factory status)" || fail "status should say a job is revising a design, got: $(factory status)"
gone OIK-75
tick
[[ "$(started OIK-75)" == 1 ]] || fail "a design the job replied on shouldn't be revised again, got $(started OIK-75)"
grep -q "Decided: Kept it small" <<<"$(factory report)" || fail "report should list what a design job decided"
# A comment from before the design went into Design Review isn't on it.
issue design-review OIK-79 'status-history: ["2026-12-03T00:00:00Z Backlog -> Design Review by Oikade Agent"]'
comment OIK-79 "the user" 2026-12-02T00:00:00Z
tick
[[ "$(started OIK-79)" == 0 ]] || fail "a comment from before the design went into Design Review shouldn't get a revision"
comment OIK-79 "the user" 2026-12-04T00:00:00Z
mode OIK-79 reply-more
tick
logged "/design OIK-79 --factory revise" || fail "a comment since the design went into Design Review should get a revision"
# The user commenting again while the job runs, after its reply, isn't its failure.
gone OIK-79
FACTORY_JOBS=0 tick
[[ "$(tail -1 "$FACTORY_STATE/runs.jsonl" | jq -r '"\(.issue) \(.outcome)"')" == "OIK-79 planned" ]] ||
	fail "a revision that replied should count, though the user commented again after it, got: $(tail -1 "$FACTORY_STATE/runs.jsonl")"
# A comment waits 15 min, for a session the user commented through to answer it.
comment OIK-77 "the user" "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
tick
[[ "$(started OIK-77)" == 0 ]] || fail "a comment made just now should wait for the session it was made in to answer it"
FACTORY_REVISE_AFTER=0 tick
logged "/design OIK-77 --factory revise" || fail "a comment old enough should get a revision"
# A comment added by hand, with no time, counts from when it was written.
fresh
issue design-review OIK-77
comment OIK-77 "Oikade Agent" 2026-12-01T00:00:00Z
printf 'Shorter, please.\n' >"$PLAN_DIR/design-review/OIK-77-an-issue/comments/reply.md"
touch -t 202612030000 "$PLAN_DIR/design-review/OIK-77-an-issue/comments/reply.md"
mode OIK-77 planned
tick
logged "/design OIK-77 --factory revise" || fail "a comment with no time, written after the agent's, should get a revision"
# A revision that doesn't reply failed.
gone OIK-77
tick
grep -q "didn't reply to the user's comment on OIK-77" "$FACTORY_STATE/runs.jsonl" || fail "a revision that doesn't reply should fail, saying why"
[[ "$(cat "$FACTORY_STATE/failures/OIK-77" 2>/dev/null)" == 1 ]] || fail "a revision that doesn't reply should count as the feature failing"
# One the plan's history has keeps the time it was added there, though it's edited since.
fresh
issue design-review OIK-78
comment OIK-78 "Oikade Agent" 2026-12-04T00:00:00Z
printf 'Shorter, please.\n' >"$PLAN_DIR/design-review/OIK-78-an-issue/comments/reply.md"
git -C "$PLAN_DIR" init -q
git -C "$PLAN_DIR" add -A
GIT_COMMITTER_DATE=2026-12-03T00:00:00Z git -C "$PLAN_DIR" commit -q -m plan
echo "Edited." >>"$PLAN_DIR/design-review/OIK-78-an-issue/comments/reply.md"
mode OIK-78 planned
FACTORY_REVISE_AFTER=0 tick
[[ "$(started OIK-78)" == 0 ]] || fail "a comment with no time, added before the agent's reply and edited since, shouldn't get a revision"

# --- Backlog features get drafts while fewer than 5 designs wait
fresh
for i in 80 81 82; do issue design-review "OIK-$i"; done
issue backlog OIK-83 'release: "v0.4.0"' 'status-history: ["2026-12-01T00:00:00Z Triage -> Backlog by the user"]'
issue backlog OIK-84 'release: "v0.3.0"'
issue backlog OIK-85 'parent: "OIK-83"'
issue backlog OIK-86 'status-history: ["2026-12-01T00:00:00Z Backlog -> Design Review by Oikade Agent", "2026-12-02T00:00:00Z Design Review -> Backlog by the user"]'
issue backlog OIK-87 'release: "Parked"'
issue backlog OIK-88 'blocked-by: ["OIK-80"]'
issue backlog OIK-89
issue todo OIK-91 'status-history: ["2026-12-01T00:00:00Z Backlog -> Todo by Oikade Agent"]'
mv "$PLAN_DIR/todo/OIK-91-an-issue" "$PLAN_DIR/backlog/"
for i in 83 84 89; do mode "OIK-$i" hang; done
tick
[[ "$(started OIK-84)$(started OIK-83)" == 11 ]] || fail "two Backlog features should get drafts while 3 designs wait, got $(started OIK-84) on OIK-84 and $(started OIK-83) on OIK-83"
logged "/design OIK-84 --factory draft" || fail "a draft should be a design job"
[[ "$(grep -oE 'Started a job on OIK-8[34]' "$tmp/out" | head -1)" == "Started a job on OIK-84" ]] || fail "the earliest release should be drafted first, got: $(cat "$tmp/out")"
for i in 85 86 87 88 91; do
	[[ "$(started "OIK-$i")" == 0 ]] || fail "OIK-$i shouldn't be drafted: a sub-issue, sent back to Backlog, Parked, blocked or moved there by hand"
done
tick
[[ "$(started OIK-89)" == 0 ]] || fail "running drafts should count toward the 5 designs, so OIK-89 waits"
mkdir -p "$PLAN_DIR/todo"
mv "$PLAN_DIR/backlog/OIK-84-an-issue" "$PLAN_DIR/design-review/"
mv "$PLAN_DIR/backlog/OIK-83-an-issue" "$PLAN_DIR/todo/"
release OIK-84
release OIK-83
mode OIK-89 draft
tick
[[ "$(started OIK-89)" == 1 ]] || fail "a draft that went to Todo should leave room for another, got $(started OIK-89)"
gone OIK-89
issue backlog OIK-92
tick
[[ "$(started OIK-92)" == 0 ]] || fail "5 designs in Design Review should start no draft"
# A draft that leaves the feature in Backlog failed.
fresh
issue backlog OIK-83
mode OIK-83 planned
tick
gone OIK-83
tick
grep -q "left OIK-83 in Backlog" "$FACTORY_STATE/runs.jsonl" || fail "a draft that leaves the feature in Backlog should fail, saying why"
# A draft's question the user has answered leaves the inbox, though 5 designs wait.
fresh
for i in 80 81 82 84; do issue design-review "OIK-$i"; done
issue backlog OIK-89
mode OIK-89 asked
tick
gone OIK-89
issue design-review OIK-85
tick
grep -q "OIK-89  Which name?" <<<"$(factory inbox)" || fail "inbox should list the draft's question"
comment OIK-89 "the user" 2099-01-01T00:00:00Z
grep -q "OIK-89" <<<"$(factory inbox)" && fail "a question the user has answered should leave the inbox, though no draft may start"

# --- design jobs run while main is red, and take no claim
fresh
runs Tests 101:failure
mode OIK-90 hang
issue todo OIK-70 "$APPROVED"
issue design-review OIK-75
comment OIK-75 "the user" 2026-12-02T00:00:00Z
ready OIK-40 OIK-70
mode OIK-40 hang
mode OIK-70 hang
mode OIK-75 claim
FACTORY_WORKTREE="$tmp/wtgit" tick
[[ "$(started OIK-90)$(started OIK-75)$(started OIK-70)$(started OIK-40)" == 1110 ]] ||
	fail "a red main should hold builds but not design jobs, got $(started OIK-90) $(started OIK-75) $(started OIK-70) $(started OIK-40)"
gone OIK-75
FACTORY_WORKTREE="$tmp/wtgit" tick
logged "plan|release OIK-75" && fail "a design job takes no claim, so its end shouldn't release one"
grep -q '"issue":"OIK-75".*"outcome":"failed".*didn.t reply' "$FACTORY_STATE/runs.jsonl" || fail "a design job that says it merged, but didn't reply, should fail"

# --- one tick at a time
fresh
ready OIK-13
mkdir -p "$FACTORY_STATE"
echo $$ >"$FACTORY_STATE/tick.lock"
grep -q "Another tick is running" <<<"$(factory tick)" || fail "a tick should wait for one that's running"
[[ "$(started OIK-13)" == 0 ]] || fail "a locked tick shouldn't start a job"
rm -f "$FACTORY_STATE/tick.lock"

if factory nope >/dev/null; then fail "an unknown command should fail"; fi

(( failed == 0 )) && echo "ok: factory"
exit "$failed"
