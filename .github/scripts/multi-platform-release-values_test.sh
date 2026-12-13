#!/usr/bin/env bash
# Tests the release logic of .github/workflows/multi-platform.yml without
# building or pushing anything.
#
# For each trigger it checks:
#   - the outputs of the "Identify Release Values" step, whose script is read
#     from the workflow file and run the way GitHub Actions runs it
#     (bash -eo pipefail), with a stub git that serves a fixed tag list;
#   - the ref the "Checkout repo" step checks out, by evaluating its "ref"
#     expression from the workflow;
#   - the image tags the "Docker Meta" step enables, by filling its "tags"
#     lines with the step's outputs and dropping the ones with enable=false.
# It also checks that "Build and Push" builds the workspace checkout.
#
# Run it from the repository root:
#
#   bash .github/scripts/multi-platform-release-values_test.sh
set -euo pipefail

workflow=".github/workflows/multi-platform.yml"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

python3 - "$workflow" "$work/step.sh" <<'PY'
import sys, yaml
wf = yaml.safe_load(open(sys.argv[1]))
step = next(s for s in wf["jobs"]["docker-build"]["steps"] if s.get("id") == "release")
open(sys.argv[2], "w").write(step["run"])
PY

# Prints the ref the checkout step checks out and the image tags the metadata
# step enables, for the event described by the environment (EVENT_NAME and
# INPUT_*) and the release step's outputs in $GITHUB_OUTPUT. An empty ref means
# actions/checkout uses its default, the commit that triggered the run. "<sha>"
# stands for the short commit SHA that docker/metadata-action fills in.
cat > "$work/render.py" <<'PY'
import os, re, sys, yaml

steps = yaml.safe_load(open(sys.argv[1]))["jobs"]["docker-build"]["steps"]
checkout = next(s for s in steps if s.get("name") == "Checkout repo")
meta = next(s for s in steps if s.get("id") == "meta")

outputs = dict(line.split("=", 1) for line in open(sys.argv[2]).read().splitlines() if "=" in line)
event = os.environ["EVENT_NAME"]
inputs = {}
if event == "workflow_dispatch":
    inputs = {"release-ver": os.environ.get("INPUT_VERSION", ""),
              "release-channel": os.environ.get("INPUT_CHANNEL", "")}
context = {"github": {"event_name": event, "event": {"inputs": inputs}},
           "steps": {"release": {"outputs": outputs}}}

def lookup(path):
    value = context
    for part in path.split("."):
        value = value.get(part) if isinstance(value, dict) else None
    return value

def truthy(v):
    return v not in (None, False, "", 0)

# A small evaluator for the GitHub Actions expression syntax the workflow uses:
# string literals, context paths, !, ==, !=, && and ||. As in Actions, && and
# || return one of their operands, and string comparison ignores case.
TOKEN = re.compile(r"\s*(?:('(?:[^']|'')*')|(&&|\|\||==|!=|!|\(|\))|(true|false|null)\b|([A-Za-z_][\w-]*(?:\.[A-Za-z_][\w-]*)*))")

def evaluate(expr):
    tokens, pos = [], 0
    while pos < len(expr.rstrip()):
        m = TOKEN.match(expr, pos)
        if not m:
            sys.exit("cannot parse expression: " + expr)
        tokens.append(m.groups()); pos = m.end()
    tokens.append((None, None, None, None))
    i = 0
    def peek(): return tokens[i][1]
    def take():
        nonlocal i; i += 1; return tokens[i - 1]
    def primary():
        s, op, lit, path = take()
        if s is not None: return s[1:-1].replace("''", "'")
        if lit is not None: return {"true": True, "false": False, "null": None}[lit]
        if path is not None: return lookup(path)
        if op == "!": return not truthy(primary())
        if op == "(":
            v = disjunction(); take(); return v
        sys.exit("unexpected token in expression: " + expr)
    def norm(v): return v.lower() if isinstance(v, str) else ("" if v is None else v)
    def comparison():
        v = primary()
        while peek() in ("==", "!="):
            op = take()[1]; w = primary()
            v = (norm(v) == norm(w)) == (op == "==")
        return v
    def conjunction():
        v = comparison()
        while peek() == "&&":
            take(); w = comparison(); v = w if truthy(v) else v
        return v
    def disjunction():
        v = conjunction()
        while peek() == "||":
            take(); w = conjunction(); v = v if truthy(v) else w
        return v
    return disjunction()

def render(value):
    if isinstance(value, bool):
        return "true" if value else "false"
    return "" if value is None else str(value)

def substitute(text):
    return re.sub(r"\$\{\{(.*?)\}\}", lambda m: render(evaluate(m.group(1))), text)

ref = (checkout.get("with") or {}).get("ref", "")
print("ref=" + substitute(ref))

tags = []
for line in substitute(meta["with"]["tags"]).splitlines():
    if not line.strip():
        continue
    attrs = dict(part.split("=", 1) for part in line.strip().split(","))
    if attrs.get("enable", "true") != "true":
        continue
    value = attrs["value"].replace("{{sha}}", "<sha>")
    if attrs["type"] == "semver" and attrs.get("pattern") != "{{version}}":
        sys.exit("unsupported semver pattern: " + line)
    tags.append(value)
print("tags=" + " ".join(tags))
PY

# A stub git whose ls-remote prints $TAGS_FILE in "<sha>\t<ref>" form. Like the
# real command, it lists refs by name unless asked for --sort=-v:refname, which
# lists them by version, newest first.
mkdir -p "$work/bin"
cat > "$work/bin/git" <<'STUB'
#!/usr/bin/env bash
[[ "$1" == "ls-remote" ]] || { echo "unexpected git call: $*" >&2; exit 1; }
if [[ " $* " == *" --sort=-v:refname "* ]]; then
  sort -t/ -k3 -V -r "$TAGS_FILE"
else
  LC_ALL=C sort "$TAGS_FILE"
fi | sed 's/^/0000000\t/'
STUB
chmod +x "$work/bin/git"

# Annotated tags list a peeled "^{}" entry next to the tag itself.
printf 'refs/tags/%s\n' v1.0.1 'v1.0.1^{}' v1.0.2 v1.0.9 v1.0.10 'v1.0.10^{}' > "$work/tags"

# The python3 on the caller's PATH, which has PyYAML; the checks below run
# with an empty environment.
python=$(command -v python3)

failures=0
fail() {
  echo "FAIL $1"; shift
  for line in "$@"; do echo "     $line"; done
  failures=$((failures + 1))
}

# check NAME OUTPUTS REF TAGS VAR=VALUE...
# OUTPUTS is the release step's outputs, REF the ref the checkout step checks
# out (empty for the triggering commit), TAGS the enabled image tags.
check() {
  local name="$1" want="$2" want_ref="$3" want_tags="$4"; shift 4
  local out="$work/out"
  : > "$out"
  if ! env -i PATH="$work/bin:/usr/bin:/bin" TAGS_FILE="${TAGS:-$work/tags}" \
      GITHUB_OUTPUT="$out" "$@" bash -eo pipefail "$work/step.sh" > /dev/null; then
    fail "$name: step exited non-zero"; return
  fi
  local got rendered got_ref got_tags
  got=$(grep -E '^(is_release|channel|version|stripped)=' "$out" | tr '\n' ' ')
  if ! rendered=$(env -i "$@" "$python" "$work/render.py" "$workflow" "$out"); then
    fail "$name: could not evaluate the checkout ref or image tags"; return
  fi
  got_ref=$(sed -n 's/^ref=//p' <<< "$rendered")
  got_tags=$(sed -n 's/^tags=//p' <<< "$rendered")
  if [[ "$got" != "$want" ]]; then
    fail "$name: release outputs" "want: $want" "got:  $got"
  elif [[ "$got_ref" != "$want_ref" ]]; then
    fail "$name: checkout ref" "want: '$want_ref'" "got:  '$got_ref'"
  elif [[ "$got_tags" != "$want_tags" ]]; then
    fail "$name: image tags" "want: $want_tags" "got:  $got_tags"
  else
    echo "ok   $name"
  fi
}

# A manual release run checks out the requested tag, so the build must use
# that checkout and not the Git context of the branch the run started from.
context=$(python3 - "$workflow" <<'PY'
import sys, yaml
steps = yaml.safe_load(open(sys.argv[1]))["jobs"]["docker-build"]["steps"]
print(next(s for s in steps if s.get("name") == "Build and Push")["with"].get("context", ""))
PY
)
if [[ "$context" == "." ]]; then
  echo "ok   build uses the workspace checkout"
else
  fail "build uses the workspace checkout" "want: context: ." "got:  context: $context"
fi

# The {{sha}} tag must name that same checkout, not the triggering commit.
meta_context=$(python3 - "$workflow" <<'PY'
import sys, yaml
steps = yaml.safe_load(open(sys.argv[1]))["jobs"]["docker-build"]["steps"]
print(next(s for s in steps if s.get("id") == "meta")["with"].get("context", ""))
PY
)
if [[ "$meta_context" == "git" ]]; then
  echo "ok   image SHA tag uses the workspace checkout"
else
  fail "image SHA tag uses the workspace checkout" "want: context: git" "got:  context: $meta_context"
fi

# A master push is an edge build: it records the newest release (sorted by
# version, so v1.0.10 beats v1.0.9, and skipping "^{}") but is not a release.
check "master push" \
  "is_release=false channel=edge version=v1.0.10 stripped=1.0.10 " \
  "" "edge-<sha> edge-latest" \
  EVENT_NAME=push GITHUB_REF=refs/heads/master

check "pushed v* tag" \
  "is_release=true channel=stable version=v1.0.11 stripped=1.0.11 " \
  "" "stable-<sha> stable-latest stable-v1.0.11 1.0.11" \
  EVENT_NAME=push GITHUB_REF=refs/tags/v1.0.11

check "published release" \
  "is_release=true channel=stable version=v1.0.11 stripped=1.0.11 " \
  "" "stable-<sha> stable-latest stable-v1.0.11 1.0.11" \
  EVENT_NAME=release RELEASE_TAG=v1.0.11 GITHUB_REF=refs/tags/v1.0.11

check "manual run without a version" \
  "is_release=false channel=edge version=v1.0.10 stripped=1.0.10 " \
  "" "edge-<sha> edge-latest" \
  EVENT_NAME=workflow_dispatch INPUT_VERSION=v INPUT_CHANNEL=stable GITHUB_REF=refs/heads/master

check "manual release run started from another branch" \
  "is_release=true channel=stable version=v1.0.3 stripped=1.0.3 " \
  "v1.0.3" "stable-<sha> stable-latest stable-v1.0.3 1.0.3" \
  EVENT_NAME=workflow_dispatch INPUT_VERSION=v1.0.3 INPUT_CHANNEL=stable GITHUB_REF=refs/heads/master

check "manual release run with an explicit edge channel" \
  "is_release=true channel=edge version=v1.0.3 stripped=1.0.3 " \
  "v1.0.3" "edge-<sha> edge-latest edge-v1.0.3 1.0.3" \
  EVENT_NAME=workflow_dispatch INPUT_VERSION=v1.0.3 INPUT_CHANNEL=edge GITHUB_REF=refs/heads/master

# Enough tags that closing the pipe early would fail the step with SIGPIPE.
for i in $(seq 1 2000); do echo "refs/tags/v0.0.$i"; done > "$work/many-tags"
TAGS="$work/many-tags" check "edge build with 2000 tags" \
  "is_release=false channel=edge version=v0.0.2000 stripped=0.0.2000 " \
  "" "edge-<sha> edge-latest" \
  EVENT_NAME=push GITHUB_REF=refs/heads/master

if (( failures > 0 )); then
  echo "$failures check(s) failed"; exit 1
fi
echo "all checks passed"
