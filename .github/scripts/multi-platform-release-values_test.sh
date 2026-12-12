#!/usr/bin/env bash
# Tests the "Identify Release Values" step of .github/workflows/multi-platform.yml.
#
# The step's script is read from the workflow file and run the way GitHub
# Actions runs it (bash -eo pipefail), with a stub git that serves a fixed tag
# list instead of calling the remote. Run it from the repository root:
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

failures=0
check() {
  local name="$1" want="$2"; shift 2
  local out="$work/out"
  : > "$out"
  if ! env -i PATH="$work/bin:/usr/bin:/bin" TAGS_FILE="${TAGS:-$work/tags}" \
      GITHUB_OUTPUT="$out" "$@" bash -eo pipefail "$work/step.sh" > /dev/null; then
    echo "FAIL $name: step exited non-zero"; failures=$((failures + 1)); return
  fi
  local got
  got=$(grep -E '^(is_release|channel|version|stripped)=' "$out" | tr '\n' ' ')
  if [[ "$got" == "$want" ]]; then
    echo "ok   $name"
  else
    echo "FAIL $name"; echo "     want: $want"; echo "     got:  $got"
    failures=$((failures + 1))
  fi
}

# A master push is an edge build: it records the newest release (sorted by
# version, so v1.0.10 beats v1.0.9, and skipping "^{}") but is not a release.
check "master push" \
  "is_release=false channel=edge version=v1.0.10 stripped=1.0.10 " \
  EVENT_NAME=push GITHUB_REF=refs/heads/master

check "pushed v* tag" \
  "is_release=true channel=stable version=v1.0.11 stripped=1.0.11 " \
  EVENT_NAME=push GITHUB_REF=refs/tags/v1.0.11

check "published release" \
  "is_release=true channel=stable version=v1.0.11 stripped=1.0.11 " \
  EVENT_NAME=release RELEASE_TAG=v1.0.11 GITHUB_REF=refs/tags/v1.0.11

check "manual run without a version" \
  "is_release=false channel=edge version=v1.0.10 stripped=1.0.10 " \
  EVENT_NAME=workflow_dispatch INPUT_VERSION=v INPUT_CHANNEL=stable GITHUB_REF=refs/heads/master

check "manual release run started from another branch" \
  "is_release=true channel=stable version=v1.0.3 stripped=1.0.3 " \
  EVENT_NAME=workflow_dispatch INPUT_VERSION=v1.0.3 INPUT_CHANNEL=stable GITHUB_REF=refs/heads/master

check "manual release run with an explicit edge channel" \
  "is_release=true channel=edge version=v1.0.3 stripped=1.0.3 " \
  EVENT_NAME=workflow_dispatch INPUT_VERSION=v1.0.3 INPUT_CHANNEL=edge GITHUB_REF=refs/heads/master

# Enough tags that closing the pipe early would fail the step with SIGPIPE.
for i in $(seq 1 2000); do echo "refs/tags/v0.0.$i"; done > "$work/many-tags"
TAGS="$work/many-tags" check "edge build with 2000 tags" \
  "is_release=false channel=edge version=v0.0.2000 stripped=0.0.2000 " \
  EVENT_NAME=push GITHUB_REF=refs/heads/master

if (( failures > 0 )); then
  echo "$failures check(s) failed"; exit 1
fi
echo "all checks passed"
