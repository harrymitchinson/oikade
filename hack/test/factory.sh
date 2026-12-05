#!/usr/bin/env bash
# factory: check that hack/factory's tick starts jobs up to its cap and never
# two on one feature, that stop drains before it unloads and stop --now ends
# them, that a feature stops after two failed jobs, that a question pauses it
# until the user comments, and that a usage limit or a spent budget starts
# nothing. claude, launchctl, osascript and gh are stubs on PATH, and so is
# hack/plan, so nothing reaches Claude, launchd or GitHub. Run by make test-hack.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
tmp=$(mktemp -d)
mkdir "$tmp/bin"
failed=0

trap 'touch "$tmp/modes/release-all" 2>/dev/null; pkill -f "$tmp/bin/claude" 2>/dev/null || true; rm -rf "$tmp"' EXIT

fail() { echo "FAIL: $*" >&2; failed=1; }

# claude does what $MODES/<issue> says, merged when it says nothing: hang until
# released, then report a merge, or merged, asked, fail, limit or crash at once.
cat >"$tmp/bin/claude" <<'STUB'
#!/usr/bin/env bash
for last; do :; done
issue=${last#/work }
issue=${issue%% *}
echo "$issue|$*" >>"$STUB_LOG"
mode=$(cat "$MODES/$issue" 2>/dev/null || echo merged)
ok() { echo '{"type":"result","is_error":false,"total_cost_usd":'"$1"',"structured_output":'"$2"'}'; }
case "$mode" in
hang)
	while [[ ! -e "$MODES/release-$issue" && ! -e "$MODES/release-all" ]]; do sleep 0.05; done
	ok 1.5 '{"outcome":"merged","prs":["#1"],"summary":"Built it.","decisions":["Chose X"],"questions":[]}'
	;;
merged) ok 2 '{"outcome":"merged","prs":["#2"],"summary":"Built the step.","decisions":["Kept the old name"],"questions":[]}' ;;
asked) ok 1 '{"outcome":"asked","summary":"Stopped to ask.","decisions":[],"questions":["Which name?"]}' ;;
fail) echo '{"type":"result","is_error":true,"subtype":"error_max_budget_usd","total_cost_usd":30,"errors":["Reached maximum budget ($30)"]}'; exit 1 ;;
limit) echo '{"type":"result","is_error":true,"total_cost_usd":0.5,"result":"Claude AI usage limit reached"}'; exit 1 ;;
crash) echo boom >&2; exit 1 ;;
esac
STUB

cat >"$tmp/plan-stub" <<'STUB'
#!/usr/bin/env bash
echo "plan|$*" >>"$STUB_LOG"
if [[ "$1" == ready ]]; then cat "$MODES/ready" 2>/dev/null || true; fi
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

printf '#!/usr/bin/env bash\nexit 0\n' >"$tmp/bin/gh"
chmod +x "$tmp/bin/"* "$tmp/plan-stub"

export PATH="$tmp/bin:$PATH" STUB_LOG="$tmp/log" MODES="$tmp/modes"
export FACTORY_ROOT="$tmp/root" FACTORY_STATE="$tmp/state" FACTORY_WORKTREE="$tmp/wt" FACTORY_PLAN="$tmp/plan-stub"
export FACTORY_PLIST="$tmp/LaunchAgents/test.factory.plist" FACTORY_LABEL=test.factory PLAN_DIR="$tmp/plan"
mkdir -p "$FACTORY_ROOT" "$FACTORY_WORKTREE/hack"
ln -s "$root/hack/factory" "$FACTORY_WORKTREE/hack/factory"

factory() { "$root/hack/factory" "$@" 2>&1; }
tick() { factory tick >>"$tmp/out"; }
started() { grep -c "^$1|" "$STUB_LOG" || true; }
ready() { printf '%s\t-\tA feature\n' "$@" >"$MODES/ready"; }
mode() { echo "$2" >"$MODES/$1"; }
logged() { grep -qF -- "$1" "$STUB_LOG"; }

# gone ISSUE: wait for the job on ISSUE to end.
gone() {
	local i
	for i in $(seq 100); do
		pgrep -f "$tmp/bin/claude .*/work $1 --factory" >/dev/null || return 0
		sleep 0.05
	done
	fail "the job on $1 didn't end"
}
release() { touch "$MODES/release-$1"; gone "$1"; }

fresh() {
	touch "$MODES/release-all" 2>/dev/null || true
	pkill -f "$tmp/bin/claude" 2>/dev/null || true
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
logged "OIK-1|-p --permission-mode auto --max-budget-usd 30 --output-format json" || fail "a job should be claude -p in auto mode with a budget"
logged "/work OIK-1 --factory" || fail "a job should run the work skill in factory mode"
logged "--session-id" || fail "a job should have a session ID, so the user can resume it"
grep -q '"session"' "$FACTORY_STATE"/jobs/*OIK-1.json || fail "the job's file should name its session"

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
out=$(factory stop --now)
grep -q "Ending 1 jobs: OIK-6" <<<"$out" || fail "stop --now should name the jobs it ends, got: $out"
gone OIK-6
[[ ! -e "$MODES/loaded" ]] || fail "stop --now should unload"
logged "plan|release OIK-6" || fail "stop --now should release the job's claim"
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
[[ -e "$FACTORY_STATE/stopped/OIK-7" ]] || fail "a feature should stop after two failed jobs"
logged "plan|release OIK-7" || fail "a failed job's claim should be released"
logged "notify|Stopped OIK-7 after 2 failed jobs" || fail "stopping a feature should notify the user"
out=$(factory inbox)
grep -q "OIK-7  Reached maximum budget" <<<"$out" || fail "inbox should list the stopped feature and why, got: $out"
factory retry OIK-7 >/dev/null
tick
[[ "$(started OIK-7)" == 3 ]] || fail "retry should let the factory start the feature again"

# A job that ends without a result is a failure too.
fresh
ready OIK-12
mode OIK-12 crash
tick
gone OIK-12
tick
grep -q "without a result: boom" "$FACTORY_STATE/runs.jsonl" || fail "a job with no result should be recorded with its stderr"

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
grep -q "OIK-8  Which name?" <<<"$(factory inbox)" || fail "inbox should list the question"
c="$PLAN_DIR/todo/OIK-8-a-feature/comments"
mkdir -p "$c"
printf -- '---\nauthor: "Oikade Agent"\ncreated: "2099-01-01T00:00:00Z"\n---\n\nA note.\n' >"$c/2099-01-01T00-00-00Z-oikade-agent.md"
tick
[[ "$(started OIK-8)" == 1 ]] || fail "an agent's comment shouldn't answer the question"
printf -- '---\nauthor: "Harry"\ncreated: "2099-01-01T00:00:01Z"\n---\n\nThe short one.\n' >"$c/2099-01-01T00-00-01Z-harry.md"
tick
[[ "$(started OIK-8)" == 2 ]] || fail "the user's comment should let the feature go on"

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
grep -q "Paused until" <<<"$(factory status)" || fail "status should say the factory is paused"

# --- a spent day's budget starts nothing
fresh
mkdir -p "$FACTORY_STATE"
jq -cn --arg t "$(date -u +%Y-%m-%dT%H:%M:%SZ)" '{job: "j", issue: "OIK-1", ended: $t, cost: 300, outcome: "merged", prs: [], summary: "", decisions: [], questions: [], unverified: []}' >"$FACTORY_STATE/runs.jsonl"
ready OIK-11
tick
[[ "$(started OIK-11)" == 0 ]] || fail "a spent budget should start nothing"
grep -q "budget of \$300 is spent" <<<"$(factory inbox)" || fail "inbox should say the budget is spent"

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
