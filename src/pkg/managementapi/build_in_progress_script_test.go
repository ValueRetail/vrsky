package managementapi

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// These tests run infrastructure/azure/build-in-progress.sh, on its own and
// through the Production check's Gate step, against a `gh` stand-in (#981).
// What the Compare step does with the answer is in TestDriftCompareStep.
//
// The stand-in holds the repository's runs, newest first, and answers
// `gh run list` the way gh does: --status filters, -L cuts (20 without it),
// -q runs the jq expression. So a query that asks for the wrong runs gets
// the wrong number, whatever it looks like. $STUB_DIR/raw replaces the
// answer, and without any fixture the stand-in fails like gh with no network.
const ghRunListStub = `#!/bin/sh
echo "$*" >> "$STUB_DIR/gh.log"
[ "$1 $2" = "run list" ] || { echo "stub gh: unexpected $*" >&2; exit 99; }
shift 2
repo="" workflow="" branch="" status="" limit=20 fields="" query=""
while [ $# -gt 0 ]; do
  case "$1" in
    --repo) repo=$2 ;;
    --workflow) workflow=$2 ;;
    --branch) branch=$2 ;;
    --status) status=$2 ;;
    -L) limit=$2 ;;
    --json) fields=$2 ;;
    -q) query=$2 ;;
    *) echo "stub gh: unexpected flag $1" >&2; exit 99 ;;
  esac
  shift 2
done
[ "$repo $workflow $branch" = "ValueRetail/vrsky build-push.yml main" ] && [ -n "$fields" ] ||
  { echo "stub gh: wrong query: repo=$repo workflow=$workflow branch=$branch json=$fields" >&2; exit 99; }
if [ -f "$STUB_DIR/raw" ]; then cat "$STUB_DIR/raw"; exit 0; fi
[ -f "$STUB_DIR/runs.json" ] || { echo "gh: HTTP 502" >&2; exit 1; }
jq -c --arg s "$status" --argjson n "$limit" '[.[] | select($s == "" or .status == $s)][:$n]' "$STUB_DIR/runs.json" |
  jq -r "${query:-.}"
`

// buildRuns is the stub's fixture: one run per status, newest first.
func buildRuns(statuses ...string) string {
	runs := make([]string, len(statuses))
	for i, s := range statuses {
		runs[i] = `{"databaseId":1,"status":"` + s + `"}`
	}
	return "[" + strings.Join(runs, ",") + "]"
}

type buildCheckRun struct {
	code           int
	stdout, stderr string
	output         string // what the step wrote to $GITHUB_OUTPUT
}

// runBuildCheck runs a bash script from the repo root's layout with the gh
// stub, an az that answers "Running", and no way to a real gh, az or kubectl.
// files are the stub's fixtures.
func runBuildCheck(t *testing.T, script string, files map[string]string) buildCheckRun {
	t.Helper()
	bash := "/bin/bash"
	if _, err := os.Stat(bash); err != nil {
		t.Skip("/bin/bash not available")
	}
	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Skip("jq not on PATH; GitHub's runner has it, this machine does not")
	}
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"gh":      ghRunListStub,
		"az":      "#!/bin/sh\necho Running\n",
		"kubectl": "#!/bin/sh\necho \"stub kubectl: must not run\" >&2\nexit 99\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil { //nolint:gosec // the stubs must be executable
			t.Fatal(err)
		}
	}
	if err := os.Symlink(jq, filepath.Join(bin, "jq")); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	output := filepath.Join(dir, "github-output")
	env := []string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + dir, "KUBECONFIG=/dev/null", "STUB_DIR=" + dir,
		"GITHUB_REPOSITORY=ValueRetail/vrsky", "GITHUB_OUTPUT=" + output, "AKS_RESOURCE_GROUP=test"}
	probe := exec.Command("/bin/sh", "-c", "command -v gh")
	probe.Env = env
	if got, err := probe.Output(); err != nil || strings.TrimSpace(string(got)) != filepath.Join(bin, "gh") {
		t.Fatalf("gh resolves to %q (%v), not the stub; refusing to run", got, err)
	}

	cmd := exec.Command(bash, "-e", "-c", script) //nolint:gosec // the repo's own script or workflow step
	cmd.Dir = root
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	r := buildCheckRun{}
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("run: %v", err)
		}
		r.code = ee.ExitCode()
	}
	r.stdout, r.stderr = stdout.String(), stderr.String()
	if strings.Contains(r.stderr, "stub gh: ") {
		t.Errorf("gh was called in a way the stub doesn't know:\n%s", r.stderr)
	}
	b, err := os.ReadFile(output) //nolint:gosec // temp file the step made
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	r.output = string(b)
	return r
}

// Every run on main that isn't completed counts. A run whose deploy job is
// the only one left, waiting to start, is `queued`; counting in_progress
// alone answered 0 for it, and the Production check could dispatch a Catch up
// that takes the deploy's place in the `production` queue.
func TestBuildInProgressScript(t *testing.T) {
	repeat := func(n int, s string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = s
		}
		return out
	}
	const script = "infrastructure/azure/build-in-progress.sh"
	cases := []struct {
		name  string
		files map[string]string // no fixture: gh fails
		want  string            // stdout; "" = the script must fail
	}{
		{"queued", map[string]string{"runs.json": buildRuns("queued")}, "1"},
		{"in_progress", map[string]string{"runs.json": buildRuns("in_progress")}, "1"},
		{"waiting", map[string]string{"runs.json": buildRuns("waiting")}, "1"},
		{"pending", map[string]string{"runs.json": buildRuns("pending")}, "1"},
		{"requested", map[string]string{"runs.json": buildRuns("requested")}, "1"},
		{"completed", map[string]string{"runs.json": buildRuns("completed")}, "0"},
		{"a mix", map[string]string{"runs.json": buildRuns("queued", "completed", "in_progress", "pending", "completed", "waiting", "requested")}, "5"},
		{"no runs", map[string]string{"runs.json": "[]"}, "0"},
		{"an old run behind 900 newer ones", map[string]string{"runs.json": buildRuns(append(repeat(900, "completed"), "queued")...)}, "1"},
		{"gh fails", nil, ""},
		{"gh answers something other than JSON", map[string]string{"raw": "<html>502 Bad Gateway</html>"}, ""},
		{"gh answers half a list", map[string]string{"raw": `[{"status":"completed"},`}, ""},
		{"gh answers an error object", map[string]string{"raw": `{"message":"Not Found"}`}, ""},
		{"gh answers nothing", map[string]string{"raw": ""}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := runBuildCheck(t, script, tc.files)
			if tc.want == "" {
				if r.code == 0 {
					t.Errorf("exited 0 with stdout %q; a build check that failed must fail the step", r.stdout)
				}
				return
			}
			if r.code != 0 || r.stdout != tc.want+"\n" {
				t.Errorf("exit %d, stdout %q; want 0 and %q alone\n%s", r.code, r.stdout, tc.want, r.stderr)
			}
		})
	}
}

// The Gate step itself, with the cluster running: it lets the check go on
// only when every build on main is completed, and fails when it can't tell.
func TestDriftGateStepWaitsForABuild(t *testing.T) {
	var gate string
	for _, st := range parseWorkflow(t, "drift-check.yml").Jobs["drift"].Steps {
		if st.ID == "gate" {
			gate = st.Run
		}
	}
	if gate == "" || strings.Contains(gate, "${{") {
		t.Fatalf("no gate step this test can run as written: %q", gate)
	}
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string // $GITHUB_OUTPUT; "" = the step must fail
	}{
		{"a deploy waiting to start", map[string]string{"runs.json": buildRuns("queued", "completed")}, "go=false\n"},
		{"a build running", map[string]string{"runs.json": buildRuns("in_progress", "completed")}, "go=false\n"},
		{"every build completed", map[string]string{"runs.json": buildRuns("completed", "completed")}, "go=true\n"},
		{"gh fails", nil, ""},
		{"gh answers nothing", map[string]string{"raw": ""}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runBuildCheck(t, gate, tc.files)
			if (r.code == 0) != (tc.want != "") || r.output != tc.want {
				t.Errorf("exit %d, output %q; want output %q\n%s%s", r.code, r.output, tc.want, r.stdout, r.stderr)
			}
		})
	}
}
