package common

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// kubectlStub serves two tenants. All claims live in the namespace "tenant".
// "own" is bound to its composite, "decoy" has its resourceRef pointed at the
// composite of "victim-claim" in the namespace "victim".
// Everything that gets written is recorded in $WRITES.
const kubectlStub = `#!/bin/sh
args="$*"
xr() { # claim namespace, claim name, instance namespace
  printf '{"spec":{"claimRef":{"namespace":"%s","name":"%s"},"parameters":{"service":{"majorVersion":"17"}},"resourceRefs":[{"kind":"XVSHNPostgreSQL","name":"%s-pg"}]},"status":{"instanceNamespace":"%s"}}' "$1" "$2" "$3" "$3"
}
case "$args" in
  *" apply "*|*"create secret"*) echo "$args" >> "$WRITES"; cat >> "$WRITES" 2>/dev/null </dev/stdin; exit 0 ;;
  *" scale "*) echo "$args" >> "$WRITES"; exit 0 ;;
  *"get secret -oname"*) echo "secret/backup-bucket-credentials"; exit 0 ;;
  *"-o template"*|*"-o jsonpath"*) echo "value"; exit 0 ;;
  *" get xvshn"*" own-xr "*|"get xvshn"*" own-xr "*) xr tenant own own-ns; exit 0 ;;
  *" get xvshn"*" victim-xr "*|"get xvshn"*" victim-xr "*) xr victim victim-claim victim-ns; exit 0 ;;
  "get xvshnpostgresqls"*" own-ns-pg "*) xr "" "" own-pg-ns; exit 0 ;;
  "-n tenant get vshn"*" own "*) echo '{"spec":{"resourceRef":{"name":"own-xr"}},"status":{"instanceNamespace":"own-ns"}}'; exit 0 ;;
  "-n tenant get vshn"*" decoy "*) echo '{"spec":{"resourceRef":{"name":"victim-xr"}},"status":{"instanceNamespace":"victim-ns"}}'; exit 0 ;;
  "-n tenant get vshn"*" unbound "*) echo '{"spec":{}}'; exit 0 ;;
  *" get secret "*|*" get sg"*) echo '{"metadata":{"namespace":"x"},"spec":{"sgCluster":"c"},"data":{}}'; exit 0 ;;
  *" get statefulset "*) exit 0 ;;
esac
echo "unexpected kubectl call: $args" >&2
exit 1
`

// TestRestoreScripts_SourceOwnership runs the actual restore scripts and ensures
// that they never write anything if the source doesn't belong to the claim.
func TestRestoreScripts_SourceOwnership(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed")
	}

	scripts := map[string]struct {
		shell, path string
		env         []string
		usesBackup  bool
	}{
		"stackgres":          {shell: "sh", path: "../vshnpostgres/scripts/copy-pg-backup.sh", usesBackup: true},
		"stackgres-keycloak": {shell: "sh", path: "../vshnpostgres/scripts/copy-pg-backup.sh", env: []string{"CLAIM_TYPE=XVSHNKeycloak"}, usesBackup: true},
		"cnpg":               {shell: "sh", path: "../vshnpostgrescnpg/scripts/copy-cnpg-backup-creds.sh"},
		"cnpg-keycloak":      {shell: "sh", path: "../vshnpostgrescnpg/scripts/copy-cnpg-backup-creds.sh", env: []string{"CLAIM_TYPE=XVSHNKeycloak"}},
		"keycloak":           {shell: "sh", path: "../vshnkeycloak/scripts/copy-kc-creds.sh"},
		"redis":              {shell: "bash", path: "../vshnredis/script/prepRestore.sh", usesBackup: true},
	}

	cases := map[string]struct {
		claim, backup string
		extraEnv      []string
		wantOK        bool
		onlyBackup    bool
	}{
		"own claim":                  {claim: "own", backup: "backup", wantOK: true},
		"claim pointing at a victim": {claim: "decoy", backup: "backup"},
		"unbound claim":              {claim: "unbound", backup: "backup"},
		"flag as claim name":         {claim: "--server=http://evil", backup: "backup"},
		"empty claim name":           {claim: "", backup: "backup"},
		"flag as backup name":        {claim: "own", backup: "--server=http://evil", onlyBackup: true},
	}

	for scriptName, s := range scripts {
		for caseName, c := range cases {
			if c.onlyBackup && !s.usesBackup {
				continue
			}
			t.Run(scriptName+"/"+caseName, func(t *testing.T) {
				t.Parallel()
				ok, writes := runRestoreScript(t, s.shell, s.path, append(append([]string{}, s.env...),
					"CLAIM_NAME="+c.claim, "SOURCE_CLAIM_NAME="+c.claim, "BACKUP_NAME="+c.backup))

				assert.Equal(t, c.wantOK, ok)
				if c.wantOK {
					assert.NotEmpty(t, writes)
				} else {
					assert.Empty(t, writes)
				}
			})
		}
	}

	for _, name := range []string{"stackgres", "cnpg"} {
		t.Run(name+"/unsupported claim type", func(t *testing.T) {
			ok, writes := runRestoreScript(t, "sh", scripts[name].path,
				[]string{"CLAIM_TYPE=XSecret", "CLAIM_NAME=own", "BACKUP_NAME=backup"})
			assert.False(t, ok)
			assert.Empty(t, writes)
		})
	}
}

func runRestoreScript(t *testing.T, shell, path string, env []string) (bool, string) {
	t.Helper()

	script, err := os.ReadFile(path)
	require.NoError(t, err)

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kubectl"), []byte(kubectlStub), 0o755))
	writes := filepath.Join(dir, "writes")

	cmd := exec.Command(shell, "-c", RestoreScript(string(script)))
	cmd.Env = append([]string{
		"PATH=" + dir + ":" + os.Getenv("PATH"),
		"WRITES=" + writes,
		"CLAIM_NAMESPACE=tenant",
		"TARGET_NAMESPACE=target",
		"TARGET_CLAIM=own",
		"CROSSPLANE_NAMESPACE=crossplane",
	}, env...)
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)

	written, readErr := os.ReadFile(writes)
	if !os.IsNotExist(readErr) {
		require.NoError(t, readErr)
	}
	return err == nil, string(written)
}
