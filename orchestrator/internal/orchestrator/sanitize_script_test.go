package orchestrator

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A clone's API is three kube-apiservers behind a round-robin balancer, each
// taking a new client CA on its own. sanitize.sh must not go on after one
// accepted request: "everywhere" needs 6 in a row, and poll retries it.
func TestSanitizeWaitsForEveryAPIServer(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	var helpers []string
	for _, line := range strings.Split(expressSanitizeScript, "\n") {
		if strings.HasPrefix(line, "poll()") || strings.HasPrefix(line, "everywhere()") {
			helpers = append(helpers, line)
		}
	}
	if len(helpers) != 2 {
		t.Fatalf("poll and everywhere helpers not found in sanitize.sh (%d)", len(helpers))
	}
	if !strings.Contains(expressSanitizeScript, `poll 300 everywhere oc --kubeconfig "$NEW" whoami`) {
		t.Error("the new admin certificate must be checked with everywhere")
	}
	script := strings.Join(helpers, "\n") + `
sleep() { :; }
n=0; flaky() { n=$((n+1)); [ $((n % 3)) -ne 0 ]; }
everywhere flaky && { echo "flaky passed"; exit 1; }
m=0; settles() { m=$((m+1)); [ $m -gt 4 ]; }
SECONDS=0; poll 300 everywhere settles || { echo "settles never passed"; exit 1; }
echo OK
`
	p := filepath.Join(t.TempDir(), "t.sh")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("bash", p).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("%v: %s", err, out)
	}
}
