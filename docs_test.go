package main

import (
	"os"
	"strings"
	"testing"
)

// readEnvTable returns the README's environment-variable table rows, so a
// check cannot pass on a name that only appears in the prose.
func readEnvTable(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	start := strings.Index(string(raw), "Environment variables:")
	if start < 0 {
		t.Fatal("README.md has no Environment variables section")
	}
	rest := string(raw[start:])
	end := strings.Index(rest, "\n###")
	if end < 0 {
		end = len(rest)
	}
	return rest[:end]
}

// A variable documented in the README table but missing from example.env is
// invisible to Docker installs, and the reverse is just as bad.
func TestDocumentedEnvVarsMatchExampleEnv(t *testing.T) {
	table := readEnvTable(t)
	example, err := os.ReadFile("example.env")
	if err != nil {
		t.Fatalf("read example.env: %v", err)
	}
	for _, name := range []string{"URWEBDASH_HOME", "COINGECKO_API_KEY", "BT_RPC_URL", "PRICE_RPC", "ROOTWATCH_RPC", "API_KEY_PATH", "URNETWORK_API_KEY", "URNETWORK_API_KEY_FILE", "USER_AUTH_FILE", "PASSWORD_FILE"} {
		if !strings.Contains(table, "| `"+name+"` |") {
			t.Errorf("README env table has no row for %s", name)
		}
		if !strings.Contains(string(example), "#"+name+"=") {
			t.Errorf("example.env has no entry for %s", name)
		}
	}
}

// readmeSection returns the README text from heading to the next heading.
func readmeSection(t *testing.T, heading string) string {
	t.Helper()
	raw, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	s := string(raw)
	start := strings.Index(s, heading+"\n")
	if start < 0 {
		t.Fatalf("README.md has no %q section", heading)
	}
	rest := s[start+len(heading):]
	if end := strings.Index(rest, "\n#"); end >= 0 {
		rest = rest[:end]
	}
	return rest
}

// The API key section and example.env must warn that the key is permanent
// full account control, not just a read-only or short-lived credential.
func TestAPIKeyDocsStateFullAccountControl(t *testing.T) {
	sec := readmeSection(t, "### Signing in with an API key")
	for _, want := range []string{
		"full control of your URnetwork account, not only read access",
		"never expires, and a password reset does not stop it",
		"change your payout wallet, create more keys and sign-in methods, or delete the account",
		"Agent keys (keys with limits) do not work here",
		"visible in `docker inspect`",
		"backup of the data folder now holds a permanent key",
	} {
		if !strings.Contains(sec, want) {
			t.Errorf("README API key section missing %q", want)
		}
	}
	example, err := os.ReadFile("example.env")
	if err != nil {
		t.Fatalf("read example.env: %v", err)
	}
	for _, want := range []string{
		"full control of your URnetwork account, not only read access",
		"never expires, and a password reset does not stop it",
		"change your payout wallet, create more keys and sign-in methods, or delete",
		"agent keys (keys with limits) do not",
		"docker inspect",
		"backup of the data folder holds",
		"delete",
		"/data/.urwebdash/api_key to go back to an auth code",
	} {
		if !strings.Contains(string(example), want) {
			t.Errorf("example.env missing %q", want)
		}
	}
}

// Uninstall docs must promise only the provider's JWT is untouched, and say
// the dashboard's key file is offered for deletion and the key revoked.
func TestUninstallDocsForAPIKey(t *testing.T) {
	sec := readmeSection(t, "### Uninstall")
	for _, want := range []string{
		"never touches the provider's JWT in `~/.urnetwork/jwt`",
		"offers to delete the dashboard-owned API key file (`~/.urwebdash/api_key`)",
		"whether you keep or delete it, revoke any key you used at https://ur.io/app/account/api-keys",
	} {
		if !strings.Contains(sec, want) {
			t.Errorf("README uninstall section missing %q", want)
		}
	}
	if strings.Contains(sec, "never touches your URnetwork credential") {
		t.Error("README uninstall still claims it never touches your URnetwork credential")
	}
}

// Going back from a saved key to an auth code needs the key file deleted.
func TestAPIKeyDocsExplainGoingBack(t *testing.T) {
	sec := readmeSection(t, "### Signing in with an API key")
	for _, want := range []string{
		"To go back to an auth code or JWT, delete the key file",
		"While the key file exists, `URNETWORK_AUTH_CODE` is ignored",
		"saved key wins over an existing JWT file",
	} {
		if !strings.Contains(sec, want) {
			t.Errorf("README API key section missing %q", want)
		}
	}
	docker := readmeSection(t, "## Docker")
	for _, want := range []string{
		"delete `/data/.urwebdash/api_key` to go back to `URNETWORK_AUTH_CODE` or `/host-jwt`",
		"saved key wins over later auth codes or a host JWT",
	} {
		if !strings.Contains(docker, want) {
			t.Errorf("README Docker section missing %q", want)
		}
	}
}

// JWT_PATH defaults to the provider's own token file: a key there is only
// safe on a file no provider uses.
func TestJWTPATHDocsWarnNotToUseProviderFile(t *testing.T) {
	raw, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	var row string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "| `JWT_PATH` |") {
			row = line
			break
		}
	}
	if row == "" {
		t.Fatal("README env table has no JWT_PATH row")
	}
	for _, want := range []string{
		"only point `JWT_PATH` at a file no provider uses",
		"default is the provider's own token file",
	} {
		if !strings.Contains(row, want) {
			t.Errorf("JWT_PATH row missing %q: %s", want, row)
		}
	}
}

// Reliability history follows the account user id, and rows saved under the
// older key fingerprint are moved there rather than hidden.
func TestReliabilityDocsHistoryFollowsUserID(t *testing.T) {
	sec := readmeSection(t, "### Signing in with an API key")
	for _, want := range []string{
		"Reliability history is keyed by that user id",
		"rows saved under an older key fingerprint are moved to the user id",
	} {
		if !strings.Contains(sec, want) {
			t.Errorf("README API key section missing %q", want)
		}
	}
	changelog, err := os.ReadFile("CHANGELOG.md")
	if err != nil {
		t.Fatalf("read CHANGELOG.md: %v", err)
	}
	if !strings.Contains(string(changelog), "Reliability history is keyed by the account user id") {
		t.Error("CHANGELOG.md does not record the user-id-keyed reliability history")
	}
}

// The Auto-refresh line states the page's timer cadence: dashboard data every
// 15s and payout stats every 5m. The numbers are the page's timers
// (index.html), so the wording has to move with them.
func TestREADMEAutoRefreshWording(t *testing.T) {
	raw, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	var line string
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(l, "- Auto-refresh:") {
			line = l
			break
		}
	}
	if line == "" {
		t.Fatal("README.md has no Auto-refresh bullet")
	}
	for _, want := range []string{"dashboard data every 15s", "payout stats every 5m"} {
		if !strings.Contains(line, want) {
			t.Errorf("Auto-refresh line %q does not say %q", line, want)
		}
	}
}

// The corrected documentation must match the loader: only the selected source
// has to load, the password pair check always applies, setup does not prompt
// when a JWT exists, and recovery keeps the saved token.
func TestSignInDocsMatchLoaderBehavior(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return string(b)
	}
	readme := read("README.md")
	for _, want := range []string{
		"Only the selected source has to load",
		"The password pair check always applies",
		"when a JWT token file already exists, setup skips the prompt",
		"Keep the JWT token file (`JWT_PATH`, Docker `/data/jwt`)",
		"remove `URNETWORK_API_KEY`, `URNETWORK_API_KEY_FILE`, `USER_AUTH_FILE` and `PASSWORD_FILE`",
	} {
		if !strings.Contains(readme, want) {
			t.Errorf("README.md missing %q", want)
		}
	}
	notes := read("releases/RELEASE_NOTES.md")
	for _, want := range []string{
		"Only the selected source has to load",
		"`USER_AUTH_FILE` or `PASSWORD_FILE` set alone is always an error",
		"clear the higher-priority sources, including the saved dashboard key file, and restart; keep the token file",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("releases/RELEASE_NOTES.md missing %q", want)
		}
	}
	if strings.Contains(notes, "token file can be removed") {
		t.Error("releases/RELEASE_NOTES.md still says the token file can be removed")
	}
	changelog := read("CHANGELOG.md")
	for _, want := range []string{
		"When it is the selected source, a set but missing, unreadable or wrong file is a clear error with no fallback",
		"a higher-priority credential wins without reading it (the Docker entrypoint warns)",
	} {
		if !strings.Contains(changelog, want) {
			t.Errorf("CHANGELOG.md missing %q", want)
		}
	}
}

// Secret-file docs: the API key file is used in place with no fallback, the
// password files are both or neither, only the session token is stored, and the
// password is named the most sensitive credential.
func TestSecretFileDocs(t *testing.T) {
	sec := readmeSection(t, "### Signing in from secret files")
	for _, want := range []string{
		"`URNETWORK_API_KEY_FILE`",
		"`USER_AUTH_FILE`",
		"`PASSWORD_FILE`",
		"never ignored: a missing, unreadable or wrong file is a clear error, with no fallback to another credential",
		"never copied into the data folder, exported into the environment of any process, or logged",
		"Set both or neither; one alone is a clear error",
		"`~/.urwebdash/password_session_token`",
		"signs in again only when the token is refused or near expiry, with backoff, never in a loop",
		"There is no plain password environment variable",
		"A password is the most sensitive of the three credentials",
		"gives full account access and works on the https://ur.io website",
		"An API key is the better choice",
	} {
		if !strings.Contains(sec, want) {
			t.Errorf("README secret files section missing %q", want)
		}
	}
	example, err := os.ReadFile("example.env")
	if err != nil {
		t.Fatalf("read example.env: %v", err)
	}
	for _, want := range []string{
		"#URNETWORK_API_KEY_FILE=",
		"#USER_AUTH_FILE=",
		"#PASSWORD_FILE=",
		"only Swarm encrypts secrets",
		"Compose ignores uid, gid and mode for file secrets",
		"password is the most sensitive",
		"an API key is the better choice",
	} {
		if !strings.Contains(string(example), want) {
			t.Errorf("example.env missing %q", want)
		}
	}
}

// Docker docs: Compose and docker run secret examples, the plaintext warning
// for plain Compose, the Swarm-only encryption, and the container-user read
// requirement (Compose ignores uid and mode for file secrets).
func TestDockerSecretFileDocs(t *testing.T) {
	docker := readmeSection(t, "## Docker")
	for _, want := range []string{
		"URNETWORK_API_KEY_FILE=/run/secrets/urnet_key",
		"secrets:",
		"/etc/urwebdash/urnet_key",
		"With plain Compose (not Swarm) a `file:` secret is only a mounted host file at `/run/secrets/...` that is **not encrypted**",
		"Only Swarm encrypts secrets",
		"Compose ignores `uid`, `gid` and `mode` for file secrets, so the container user must be able to read the file",
		"chown 1000:1000 urnet_key && chmod 0400 urnet_key",
		"-v /path/on/host/urnet_key:/run/secrets/urnet_key:ro",
		"With plain `docker run`, bind-mount the key file read-only (also an unencrypted mounted host file; only Swarm encrypts secrets)",
		"USER_AUTH_FILE=/run/secrets/urnet_user",
		"PASSWORD_FILE=/run/secrets/urnet_password",
		"password is the most sensitive credential because it gives full account access and works on the website; an API key is the better choice",
	} {
		if !strings.Contains(docker, want) {
			t.Errorf("README Docker section missing %q", want)
		}
	}
	for _, row := range []struct {
		prefix string
		want   []string
	}{
		{"| `URNETWORK_API_KEY_FILE` |", []string{"never copied into the data folder", "no fallback", "able to read it"}},
		{"| `USER_AUTH_FILE` |", []string{"both", "password is the most sensitive", "API key is the better choice"}},
		{"| `PASSWORD_FILE` |", []string{"password_session_token", "mode 0600", "never the password or user name"}},
	} {
		var line string
		for _, l := range strings.Split(readmeSection(t, "Environment variables:"), "\n") {
			if strings.HasPrefix(l, row.prefix) {
				line = l
				break
			}
		}
		if line == "" {
			t.Errorf("README env table has no %s row", row.prefix)
			continue
		}
		for _, want := range row.want {
			if !strings.Contains(line, want) {
				t.Errorf("%s row missing %q: %s", row.prefix, want, line)
			}
		}
	}
	changelog, err := os.ReadFile("CHANGELOG.md")
	if err != nil {
		t.Fatalf("read CHANGELOG.md: %v", err)
	}
	for _, want := range []string{"URNETWORK_API_KEY_FILE", "PASSWORD_FILE", "password_session_token"} {
		if !strings.Contains(string(changelog), want) {
			t.Errorf("CHANGELOG.md missing %q", want)
		}
	}
}

// example.env must not offer a literal API key placeholder in .env; it should
// point key setups at the read-only secret file documented in README.
func TestExampleEnvAvoidsLiteralKeyPlaceholder(t *testing.T) {
	raw, err := os.ReadFile("example.env")
	if err != nil {
		t.Fatal(err)
	}
	example := string(raw)
	if strings.Contains(example, "URNETWORK_API_KEY=urn_") {
		t.Error("example.env still offers a literal API key placeholder")
	}
	for _, want := range []string{
		"URNETWORK_API_KEY_FILE below",
		"read-only secret file",
		"never as a literal value in this file or a",
		"#URNETWORK_API_KEY=\n",
	} {
		if !strings.Contains(example, want) {
			t.Errorf("example.env missing %q", want)
		}
	}
}

// Docker command examples keep secret values out of arguments and .env; the
// password Compose example is a complete file and variables are forwarded by
// name alone.
func TestDockerDocsKeepSecretsOutOfArguments(t *testing.T) {
	docker := readmeSection(t, "## Docker")
	for _, bad := range []string{
		"-e URNETWORK_API_KEY=",
		"URNETWORK_API_KEY='urn_",
		"Set `URNETWORK_API_KEY` in `.env`",
		"chmod 0444",
		"0444",
		"file: ./urnet_key",
		"file: ./urnet_user",
		"file: ./urnet_password",
	} {
		if strings.Contains(docker, bad) {
			t.Errorf("README Docker section still recommends %q", bad)
		}
	}
	for _, want := range []string{
		"-e URNETWORK_API_KEY_FILE \\",
		"-e USER_AUTH_FILE \\",
		"-e PASSWORD_FILE \\",
		"replace the whole service and top-level secret sections",
		"services:\n  urwebdash:",
		"secrets:\n  urnet_user:",
		"urnet_password:\n    file: /etc/urwebdash/urnet_password",
		"URNETWORK_API_KEY_FILE=/run/secrets/urnet_key",
	} {
		if !strings.Contains(docker, want) {
			t.Errorf("README Docker section missing %q", want)
		}
	}
	example, err := os.ReadFile("example.env")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(example), "0444") || strings.Contains(string(example), "./urnet_") {
		t.Error("example.env still suggests a world-readable mode or a project-local secret")
	}
}

// Uninstall docs say the secret files named by the environment are never
// deleted, and the saved password token is offered for deletion.
func TestUninstallDocsSecretFiles(t *testing.T) {
	sec := readmeSection(t, "### Uninstall")
	for _, want := range []string{
		"the saved password sign-in token (`~/.urwebdash/password_session_token`)",
		"It never deletes the secret files named by `URNETWORK_API_KEY_FILE`, `USER_AUTH_FILE` or `PASSWORD_FILE`",
	} {
		if !strings.Contains(sec, want) {
			t.Errorf("README uninstall section missing %q", want)
		}
	}
}

// Docker secret-file creation steps keep the key and password files owner-only
// from the first write, and never empty a file that already exists.
func TestDockerSecretFilesCreatedOwnerOnly(t *testing.T) {
	notes, err := os.ReadFile("releases/RELEASE_NOTES.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"umask 077\nmkdir -p ~/urwebdash && cd ~/urwebdash\ntouch urnet_key && chmod 600 urnet_key",
		"umask 077\nmkdir -p ~/urwebdash && cd ~/urwebdash\ntouch urnet_user urnet_password && chmod 600 urnet_user urnet_password",
	} {
		if !strings.Contains(string(notes), want) {
			t.Errorf("releases/RELEASE_NOTES.md missing safe Docker secret steps %q", want)
		}
	}
	if strings.Contains(string(notes), "/dev/null urnet_") {
		t.Error("releases/RELEASE_NOTES.md empties a credential file that may already exist")
	}
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"touch ~/.config/urwebdash-secrets/urnet_user && chmod 600 ~/.config/urwebdash-secrets/urnet_user",
		"sudo touch /etc/urwebdash/urnet_key && sudo chmod 600 /etc/urwebdash/urnet_key",
		"sudo touch /etc/urwebdash/urnet_user && sudo chmod 600 /etc/urwebdash/urnet_user",
		"sudo touch /etc/urwebdash/urnet_password && sudo chmod 600 /etc/urwebdash/urnet_password",
	} {
		if !strings.Contains(string(readme), want) {
			t.Errorf("README.md missing safe secret-file creation %q", want)
		}
	}
}

// Docker backup guidance must mention the external secret files.
func TestDockerBackupDocsIncludeSecretFiles(t *testing.T) {
	sec := readmeSection(t, "## Docker")
	if strings.Contains(sec, "All state lives") {
		t.Error("README Docker section still claims all state is in the volume and .env")
	}
	for _, want := range []string{
		"Secret files named by `URNETWORK_API_KEY_FILE`, `USER_AUTH_FILE` or `PASSWORD_FILE` live outside the volume",
		"back them up securely too, or provide replacement credential files before restoring the container",
	} {
		if !strings.Contains(sec, want) {
			t.Errorf("README Docker backup guidance missing %q", want)
		}
	}
}
