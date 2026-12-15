package managementapi

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	// One kubectl apply and its arguments, up to the end of the command.
	kubectlApplyRE = regexp.MustCompile("kubectl\\b[^|;&`]*?\\bapply\\b[^|;&`]*")
	// The repo paths in it: -f x, -f=x, --filename x, -k x.
	applyPathRE = regexp.MustCompile(`(?:^|\s)(?:-f|-k|--filename|--kustomize)[=\s]\s*(?:\./)?(infrastructure/kubernetes/[^\s"'),]*)`)
	// "Don't", "do not" or "never" right before the command, with no more
	// than "run" or "use" between: "Don't forget to run" is an instruction.
	saysNotToRE    = regexp.MustCompile("(?i)\\b(?:don['’]t|do not|never|must not)(?:\\s+(?:ever\\s+)?(?:run|use))?\\s+[`'\"]?$")
	manifestImgRE  = regexp.MustCompile(`(?mi)^[ \t-]*image(?:Name)?:[ \t]*["']?(ghcr\.io/\S+?)["']?[ \t]*(?:#.*)?$`)
	continuationRE = regexp.MustCompile(`\\\n\s*`)
)

// publicGHCR are the ghcr.io images anyone can pull. Ours are not: nothing
// pushes ghcr.io/valueretail/..., the name only exists on k3d, where
// k3d-load-images.sh imports it.
var publicGHCR = []string{"ghcr.io/cloudnative-pg/"}

// badApplies returns the `kubectl apply`s in a docs page that name a manifest
// the cluster can't run. images lists the ghcr.io images behind a repo path.
// In a code block every command counts, comments don't; in prose a command
// right after "don't", "never" or the like is allowed.
func badApplies(page string, images func(path string) []string) []string {
	var bad []string
	check := func(text string, prose bool) {
		for _, loc := range kubectlApplyRE.FindAllStringIndex(text, -1) {
			if prose && saysNotToRE.MatchString(text[:loc[0]]) {
				continue
			}
			for _, m := range applyPathRE.FindAllStringSubmatch(text[loc[0]:loc[1]], -1) {
				for _, img := range images(m[1]) {
					bad = append(bad, m[1]+" ("+img+")")
				}
			}
		}
	}
	// A prose sentence or a code span may wrap; a command in a code block
	// ends with its line unless a backslash continues it.
	var prose []string
	flush := func() { check(strings.Join(prose, " "), true); prose = nil }
	inCode := false
	for _, line := range strings.Split(continuationRE.ReplaceAllString(page, " "), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~"):
			flush()
			inCode = !inCode
		case inCode:
			if !strings.HasPrefix(line, "#") {
				check(line, false)
			}
		case line == "":
			flush()
		default:
			prose = append(prose, line)
		}
	}
	flush()
	return bad
}

// The manifests under infrastructure/kubernetes are shared with the local
// k3d path. Those that name a ghcr.io image can't be applied to production:
// it pulls from ACR, the new pods end up in ImagePullBackOff and the rollout
// hangs. billing.md told operators to do that (#979).
func TestDocsNeverApplyAGHCRManifest(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	images := func(path string) []string {
		var found []string
		err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(path)), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || (filepath.Ext(p) != ".yaml" && filepath.Ext(p) != ".yml") {
				return err
			}
			body, err := os.ReadFile(p) //nolint:gosec // a manifest inside the repo
			if err != nil {
				return err
			}
		next:
			for _, m := range manifestImgRE.FindAllStringSubmatch(string(body), -1) {
				for _, public := range publicGHCR {
					if strings.HasPrefix(m[1], public) {
						continue next
					}
				}
				found = append(found, m[1])
			}
			return nil
		})
		if err != nil {
			t.Errorf("a docs page applies %s: %v", path, err)
		}
		return found
	}

	// The check on fixed pages, with the real manifests behind them.
	const api = "infrastructure/kubernetes/management-api/deployment.yaml"
	for _, tc := range []struct {
		name, page string
		bad        int
	}{
		{"billing.md before #979", "```bash\nkubectl apply -n vrsky-platform -f " + api + "\n```\n", 1},
		{"namespace first", "```\nkubectl -n vrsky-platform apply --filename=" + api + "\n```\n", 1},
		{"continued line", "```\nkubectl apply \\\n  -f " + api + "\n```\n", 1},
		{"indented block in a list", "3. Apply:\n\n   ```bash\n   kubectl apply -f " + api + "\n   ```\n", 1},
		{"the directory", "```\nkubectl apply -f infrastructure/kubernetes/ui/\n```\n", 1},
		{"second of two files", "```\nkubectl apply -f infrastructure/kubernetes/management-api/pdb.yaml -f " + api + "\n```\n", 1},
		{"a code span", "To add one, run\n`kubectl apply -f\n" + api + "`.\n", 1},
		{"a warning about something else", "Don't edit the pod. Run `kubectl apply -f " + api + "`.\n", 1},
		{"don't forget to", "Don't forget to run `kubectl apply -f " + api + "`.\n", 1},
		{"don't just", "Don't just edit the file: run `kubectl apply -f " + api + "`.\n", 1},
		{"prose that says not to", "Don't\n`kubectl apply -f " + api + "` here.\n", 0},
		{"prose that says never to", "Never run `kubectl apply -f infrastructure/kubernetes/ui/`.\n", 0},
		{"prose that says do not run", "Do not run `kubectl apply -f " + api + "`.\n", 0},
		{"a comment in a block", "```\n# not: kubectl apply -f " + api + "\n```\n", 0},
		{"an ACR image", "```\nkubectl apply -f infrastructure/kubernetes/alert-responder/deployment.yaml\n```\n", 0},
		{"a manifest without an image", "```\nkubectl apply -f infrastructure/kubernetes/management-api/pdb.yaml\n```\n", 0},
		{"a public ghcr.io image", "```\nkubectl apply -f infrastructure/kubernetes/postgresql/cnpg-cluster.yaml\n```\n", 0},
		{"another command's -f", "```\nkubectl set env -f " + api + " A=b\n```\n", 0},
	} {
		if got := badApplies(tc.page, images); len(got) != tc.bad {
			t.Errorf("%s: found %q, want %d", tc.name, got, tc.bad)
		}
	}

	applies := 0
	err := filepath.WalkDir(filepath.Join(root, "docs"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(p) != ".md" {
			return err
		}
		body, err := os.ReadFile(p) //nolint:gosec // a page inside the repo
		if err != nil {
			return err
		}
		for _, b := range badApplies(string(body), func(path string) []string { applies++; return images(path) }) {
			t.Errorf("%s tells operators to kubectl apply %s; production can't pull that image. "+
				"Change the running deployment (kubectl set env / patch) and the manifest in a PR instead", p, b)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if applies == 0 {
		t.Error("no docs page applies a manifest any more, or the patterns above no longer find them")
	}
}
