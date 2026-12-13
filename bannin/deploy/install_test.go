// Package deploy holds the files installed on a VPN server; its tests run
// the functions of install.sh (download, signature check) in a shell with
// stand-ins for curl and cosign. Nothing is installed.
package deploy

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The stand-in for curl: logs "<url> header=<the header line or ->
// location=<yes|no>" and answers by URL — a redirect (status and target, as
// --write-out '%{http_code} %{redirect_url}' prints them) or a body.
const fakeCurl = `#!/bin/sh
out=""; hdr="-"; loc=no; wo=no; url=""
while [ $# -gt 0 ]; do
  case "$1" in
    --output) out="$2"; shift ;;
    --header) hdr="$(cat "${2#@}")"; shift ;;
    --write-out) wo=yes; shift ;;
    --proto|--proto-redir) shift ;;
    --location) loc=yes ;;
    --*) ;;
    *) url="$1" ;;
  esac
  shift
done
echo "$url header=$hdr location=$loc" >> "$CURL_LOG"
case "$url" in
  https://src.example.com/elsewhere) code=302; next=https://cdn.example.net/file ;;
  https://src.example.com/same)      code=302; next=https://SRC.example.com/final ;;
  https://src.example.com/SAME-port) code=302; next=https://SRC.example.com:8443/final ;;
  https://src.example.com/loop)      code=302; next=https://src.example.com/loop ;;
  https://src.example.com/plain)     code=302; next=http://cdn.example.net/file ;;
  https://src.example.com/missing)   echo "curl: (22) 404" >&2; exit 22 ;;
  *) code=200; next=""; echo body > "$out" ;;
esac
if [ "$wo" = yes ]; then printf '%s %s' "$code" "$next"; fi
`

// The stand-in for cosign: logs its arguments, exits with $COSIGN_EXIT.
const fakeCosign = `#!/bin/sh
if [ "$1 $2" = "verify-blob --help" ]; then echo "  --new-bundle-format   expect the new bundle format"; exit 0; fi
echo "$*" >> "$COSIGN_LOG"
echo "cosign says: exit ${COSIGN_EXIT:-0}" >&2
exit "${COSIGN_EXIT:-0}"
`

type shEnv struct {
	t      *testing.T
	shell  string
	dir    string
	script string
}

func newShEnv(t *testing.T, shell string, withCosign bool) *shEnv {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	if _, err := exec.LookPath(shell); err != nil {
		t.Skipf("no %s", shell)
	}
	script, err := filepath.Abs("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	e := &shEnv{t: t, shell: shell, dir: t.TempDir(), script: script}
	bin := filepath.Join(e.dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil { // #nosec G301 -- a directory of executables for the test
		t.Fatal(err)
	}
	e.write("bin/curl", fakeCurl, 0o755)
	if withCosign {
		e.write("bin/cosign", fakeCosign, 0o755)
	}
	e.write("token", "s3cret\n", 0o600)
	e.write("SHA256SUMS", "0000  x\n", 0o644)
	return e
}

func (e *shEnv) write(name, body string, mode os.FileMode) {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(e.dir, name), []byte(body), mode); err != nil { // #nosec G306 G703 -- test files, some executable
		e.t.Fatal(err)
	}
}

func (e *shEnv) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(e.dir, name)) // #nosec G304 G703 -- a file of the test
	return string(b)
}

// run sources install.sh (functions only) and runs body; it returns the
// combined output and the exit code.
func (e *shEnv) run(body string, env ...string) (string, int) {
	e.t.Helper()
	_ = os.Remove(filepath.Join(e.dir, "curl.log"))
	_ = os.Remove(filepath.Join(e.dir, "cosign.log"))
	_ = os.Remove(filepath.Join(e.dir, "SHA256SUMS.sigstore.json"))
	cmd := exec.Command(e.shell, "-c", `set -eu; . "$INSTALL_SH"; `+body) // #nosec G204 -- the shell and the script under test
	cmd.Dir = e.dir
	// cosign must come from the stand-in only: the usual system directories
	// do not have it.
	cmd.Env = append([]string{
		"PATH=" + filepath.Join(e.dir, "bin") + ":/usr/bin:/bin",
		"INSTALL_SH=" + e.script, "BANNIN_INSTALL_FUNCTIONS_ONLY=1",
		"CURL_LOG=" + filepath.Join(e.dir, "curl.log"), "COSIGN_LOG=" + filepath.Join(e.dir, "cosign.log"),
	}, env...)
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			e.t.Fatalf("%v: %s", err, out)
		}
		code = ee.ExitCode()
	}
	return string(out), code
}

func shells(t *testing.T, f func(t *testing.T, shell string)) {
	for _, sh := range []string{"sh", "dash", "bash"} {
		t.Run(sh, func(t *testing.T) { f(t, sh) })
	}
}

// A token header is sent only to the host of the download URL; a redirect
// to another host is followed without it (curl would carry a header named
// PRIVATE-TOKEN or DEPLOY-TOKEN along).
func TestInstallFetchKeepsTokenOnItsHost(t *testing.T) {
	shells(t, func(t *testing.T, shell string) {
		e := newShEnv(t, shell, false)
		withToken := func(header string) string {
			line := header + ": s3cret"
			if header == "Authorization" {
				line = "Authorization: Bearer s3cret"
			}
			return `HDR="$PWD/hdr"; printf '%s\n' '` + line + `' > "$HDR"; `
		}
		for _, header := range []string{"PRIVATE-TOKEN", "Authorization"} {
			out, code := e.run(withToken(header) + `fetch https://src.example.com/elsewhere "$PWD/got"`)
			log := strings.Split(strings.TrimSpace(e.read("curl.log")), "\n")
			if code != 0 || len(log) != 2 || e.read("got") != "body\n" {
				t.Fatalf("%s: exit %d, %q\n%s", header, code, log, out)
			}
			if !strings.Contains(log[0], "https://src.example.com/elsewhere header="+header) || !strings.Contains(log[0], "s3cret") {
				t.Fatalf("%s: the first request must carry the token: %s", header, log[0])
			}
			if log[1] != "https://cdn.example.net/file header=- location=no" {
				t.Fatalf("%s: the redirect to another host: %s", header, log[1])
			}
		}
		// The same host (whatever the letter case): the token goes along.
		out, code := e.run(withToken("DEPLOY-TOKEN") + `fetch https://src.example.com/same "$PWD/got"`)
		if log := e.read("curl.log"); code != 0 || strings.Count(log, "header=DEPLOY-TOKEN: s3cret") != 2 {
			t.Fatalf("same host: exit %d\n%s\n%s", code, log, out)
		}
		// Another port is another origin.
		_, code = e.run(withToken("DEPLOY-TOKEN") + `fetch https://src.example.com/SAME-port "$PWD/got"`)
		if log := e.read("curl.log"); code != 0 || strings.Count(log, "s3cret") != 1 {
			t.Fatalf("another port: exit %d\n%s", code, log)
		}
		// No downgrade to http, no endless loop, an HTTP error is an error.
		for _, path := range []string{"plain", "loop", "missing"} {
			if out, code := e.run(withToken("DEPLOY-TOKEN") + `fetch https://src.example.com/` + path + ` "$PWD/got"`); code == 0 {
				t.Fatalf("%s: accepted\n%s", path, out)
			}
		}
		if n := strings.Count(e.read("curl.log"), "\n"); n != 1 {
			t.Fatalf("an HTTP error was retried: %d requests", n)
		}
		// Without a token curl follows redirects itself, https only.
		if _, code := e.run(`fetch https://src.example.com/file "$PWD/got"`); code != 0 ||
			strings.TrimSpace(e.read("curl.log")) != "https://src.example.com/file header=- location=yes" {
			t.Fatalf("without a token: exit %d: %s", code, e.read("curl.log"))
		}
	})
}

const (
	projectIdentity = "https://github.com/ifZenElse-team/watari/.github/workflows/release.yml@refs/tags/v1.2.3"
	projectIssuer   = "https://token.actions.githubusercontent.com"
)

func TestInstallVerifySignature(t *testing.T) {
	shells(t, func(t *testing.T, shell string) {
		const verify = `VERSION=1.2.3; verify_signature "$PWD"; echo reached-the-end`
		const bundle = `echo '{}' > "$PWD/SHA256SUMS.sigstore.json"; `

		// cosign installed, a project release: verified against the release
		// workflow at the tag of the version.
		e := newShEnv(t, shell, true)
		out, code := e.run(bundle + verify)
		args := e.read("cosign.log")
		if code != 0 || !strings.Contains(out, "signature verified") || !strings.Contains(out, "reached-the-end") {
			t.Fatalf("verified: exit %d\n%s", code, out)
		}
		for _, want := range []string{"verify-blob", "--new-bundle-format", "--bundle /", "/SHA256SUMS.sigstore.json --certificate-identity",
			"--certificate-identity " + projectIdentity, "--certificate-oidc-issuer " + projectIssuer, "/SHA256SUMS\n"} {
			if !strings.Contains(args, want) {
				t.Fatalf("cosign arguments lack %q: %s", want, args)
			}
		}
		// A signature that does not verify stops everything.
		out, code = e.run(bundle+verify, "COSIGN_EXIT=1")
		if code == 0 || strings.Contains(out, "reached-the-end") || !strings.Contains(out, "does not verify") || !strings.Contains(out, "cosign says") {
			t.Fatalf("a bad signature: exit %d\n%s", code, out)
		}
		// A downloaded release without a bundle, cosign here: not a way around.
		out, code = e.run(verify)
		if code == 0 || !strings.Contains(out, "no SHA256SUMS.sigstore.json at the download source") {
			t.Fatalf("no bundle: exit %d\n%s", code, out)
		}
		// Files from a directory without a bundle: a warning, unless required.
		out, code = e.run(`SRC_DIR="$PWD"; ` + verify)
		if code != 0 || !strings.Contains(out, "WARNING: THE RELEASE SIGNATURE WAS NOT VERIFIED") || !strings.Contains(out, "reached-the-end") {
			t.Fatalf("a directory without a bundle: exit %d\n%s", code, out)
		}
		if out, code = e.run(`SRC_DIR="$PWD"; REQUIRE_SIG=1; ` + verify); code == 0 || !strings.Contains(out, "required (-S)") {
			t.Fatalf("a directory without a bundle, required: exit %d\n%s", code, out)
		}
		// Another download source: the identity is not guessed.
		mirror := `URL_TEMPLATE='https://mirror.example.com/{version}/{file}'; `
		out, code = e.run(mirror + bundle + verify)
		if code != 0 || !strings.Contains(out, "no signer identity was given (-I)") || e.read("cosign.log") != "" {
			t.Fatalf("a mirror: exit %d\n%s", code, out)
		}
		if out, code = e.run(mirror + `REQUIRE_SIG=1; ` + bundle + verify); code == 0 {
			t.Fatalf("a mirror, required: accepted\n%s", out)
		}
		out, code = e.run(mirror + `SIGNER_IDENTITY='https://ci.example.com/release@v{version}'; SIGNER_ISSUER=https://issuer.example.com; ` + bundle + verify)
		if args := e.read("cosign.log"); code != 0 || !strings.Contains(args, "--certificate-identity https://ci.example.com/release@v1.2.3 --certificate-oidc-issuer https://issuer.example.com") {
			t.Fatalf("a mirror with an identity: exit %d\n%s\n%s", code, out, args)
		}

		// cosign not installed: a loud warning with the command, and on; with
		// -S the installation stops.
		e = newShEnv(t, shell, false)
		out, code = e.run(bundle + verify)
		if code != 0 || !strings.Contains(out, "cosign is not installed") || !strings.Contains(out, "reached-the-end") ||
			!strings.Contains(out, "--certificate-identity "+projectIdentity) {
			t.Fatalf("no cosign: exit %d\n%s", code, out)
		}
		if out, code = e.run(`REQUIRE_SIG=1; ` + bundle + verify); code == 0 || strings.Contains(out, "reached-the-end") {
			t.Fatalf("no cosign, required: exit %d\n%s", code, out)
		}
	})
}

// The usage text printed for a wrong option is the header of the script.
func TestInstallUsageIsTheHeader(t *testing.T) {
	e := newShEnv(t, "sh", false)
	cmd := exec.Command("sh", e.script, "-x") // #nosec G204 -- the script under test; an unknown option exits before anything is done
	out, _ := cmd.CombinedOutput()
	s := string(out)
	if !strings.Contains(s, "install.sh -v 1.2.3 [-p]") || !strings.Contains(s, "BANNIN_ALLOW_PRERELEASE=1") ||
		!strings.Contains(s, "makes the signature mandatory") || strings.Contains(s, "set -eu") {
		t.Fatalf("usage:\n%s", s)
	}
}

const rcIdentity = "https://github.com/ifZenElse-team/watari/.github/workflows/release.yml@refs/tags/v1.8.0-rc.9"

// A pre-release version is refused unless -p (or BANNIN_ALLOW_PRERELEASE=1)
// allows it; the refusal names the flag.
func TestInstallPrereleaseNeedsOptIn(t *testing.T) {
	shells(t, func(t *testing.T, shell string) {
		e := newShEnv(t, shell, false)
		const ok = `check_version; echo "accepted $VERSION"`
		for _, v := range []string{"1.8.0-rc.9", "1.2.3-alpha", "1.2.3-beta.2.x-y"} {
			out, code := e.run(`parse_args -v ` + v + `; ` + ok)
			if code == 0 || !strings.Contains(out, "-v "+v+": a pre-release version is installed only with -p") ||
				!strings.Contains(out, "BANNIN_ALLOW_PRERELEASE=1") {
				t.Fatalf("%s without -p: exit %d\n%s", v, code, out)
			}
			for _, allow := range []struct {
				args string
				env  []string
			}{{"-p -v " + v, nil}, {"-v " + v + " -p", nil}, {"-v " + v, []string{"BANNIN_ALLOW_PRERELEASE=1"}}} {
				out, code := e.run(`parse_args `+allow.args+`; `+ok, allow.env...)
				if code != 0 || !strings.Contains(out, "accepted "+v) {
					t.Fatalf("%s %v: exit %d\n%s", allow.args, allow.env, code, out)
				}
			}
		}
		// A release version needs no flag; -p does not loosen the format.
		if out, code := e.run(`parse_args -v 1.2.3; ` + ok); code != 0 || !strings.Contains(out, "accepted 1.2.3") {
			t.Fatalf("a release: exit %d\n%s", code, out)
		}
		for _, v := range []string{"v1.2.3", "1.2", "1.2.3-", "1.2.3-rc..1", "1.2.3+build", "1.2.3-rc.1+build", "v1.8.0-rc.9"} {
			if out, code := e.run(`parse_args -p -v '` + v + `'; ` + ok); code == 0 || !strings.Contains(out, "-v: a release version like 1.2.3") {
				t.Fatalf("%q with -p: exit %d\n%s", v, code, out)
			}
		}
		if out, code := e.run(`parse_args -v 1.2.3; `+ok, "BANNIN_ALLOW_PRERELEASE=yes"); code == 0 {
			t.Fatalf("BANNIN_ALLOW_PRERELEASE=yes: accepted\n%s", out)
		}
	})
}

// A release candidate goes the way of a release: the files of the tag
// v<version>, the signature of the release workflow at that tag, the
// version the binary reports.
func TestInstallPrereleaseLikeARelease(t *testing.T) {
	shells(t, func(t *testing.T, shell string) {
		e := newShEnv(t, shell, true)
		const v = `parse_args -p -v 1.8.0-rc.9; check_version; `
		out, code := e.run(v + `release_url bannin-linux-amd64; echo; release_url SHA256SUMS.sigstore.json; echo`)
		if want := "https://github.com/ifZenElse-team/watari/releases/download/v1.8.0-rc.9/bannin-linux-amd64\n" +
			"https://github.com/ifZenElse-team/watari/releases/download/v1.8.0-rc.9/SHA256SUMS.sigstore.json\n"; code != 0 || out != want {
			t.Fatalf("URLs: exit %d\n%s", code, out)
		}
		out, code = e.run(v + `echo '{}' > "$PWD/SHA256SUMS.sigstore.json"; verify_signature "$PWD"`)
		if args := e.read("cosign.log"); code != 0 || !strings.Contains(args, "--certificate-identity "+rcIdentity+" ") ||
			!strings.Contains(out, "signed by "+rcIdentity) {
			t.Fatalf("signature: exit %d\n%s\n%s", code, out, args)
		}
		// Without cosign the command to verify by hand names the same tag.
		e = newShEnv(t, shell, false)
		out, code = e.run(v + `echo '{}' > "$PWD/SHA256SUMS.sigstore.json"; verify_signature "$PWD"`)
		if code != 0 || !strings.Contains(out, "--certificate-identity "+rcIdentity+" ") {
			t.Fatalf("no cosign: exit %d\n%s", code, out)
		}
		// `bannin version` of the release candidate prints "bannin v1.8.0-rc.9 (…)".
		if out, code := e.run(v + `check_binary_version 'bannin v1.8.0-rc.9 (go1.25.0, linux/amd64)'; echo same`); code != 0 || !strings.Contains(out, "same") {
			t.Fatalf("the version of the binary: exit %d\n%s", code, out)
		}
		for _, got := range []string{"bannin v1.8.0 (go1.25.0, linux/amd64)", "bannin v1.8.0-rc.90 (go1.25.0, linux/amd64)", "bannin v1x8x0-rc.9 (go1.25.0, linux/amd64)"} {
			if out, code := e.run(v + `check_binary_version '` + got + `'`); code == 0 || !strings.Contains(out, "reports another version") {
				t.Fatalf("%q accepted for 1.8.0-rc.9: exit %d\n%s", got, code, out)
			}
		}
		if out, code := e.run(`VERSION=1.8.0; check_binary_version 'bannin v1.8.0-rc.9 (go1.25.0, linux/amd64)'`); code == 0 {
			t.Fatalf("a release candidate accepted for the release:\n%s", out)
		}
	})
}

// What install.sh says about the binary: a first installation, an update
// (from which version to which, and that the configuration, keys, clients
// and state were not touched), a binary of the same version that differed,
// and the same version already running. The version comes from the binary
// that was there; none, or one that does not run, is a first installation.
func TestInstallSaysWhatWasReplaced(t *testing.T) {
	shells(t, func(t *testing.T, shell string) {
		e := newShEnv(t, shell, false)
		e.write("bin/old-bannin", "#!/bin/sh\n[ \"$1\" = version ] && echo 'bannin v1.8.0 (go1.25.5, linux/amd64)'\n", 0o755)
		e.write("bin/broken-bannin", "#!/bin/sh\nexit 3\n", 0o755)
		base := `VERSION=1.9.0-rc.1; GOT="bannin v1.9.0-rc.1 (go1.25.5, linux/amd64)"; `
		for _, c := range []struct{ body, want string }{
			{`say_binary "$(binary_version "$PWD/bin/old-bannin")"`, "updated bannin v1.8.0 → v1.9.0-rc.1 (/usr/local/bin/bannin)\n"},
			{`say_binary "$(binary_version "$PWD/bin/none")"`, "installed /usr/local/bin/bannin (bannin v1.9.0-rc.1 (go1.25.5, linux/amd64))\n"},
			{`say_binary "$(binary_version "$PWD/bin/broken-bannin")"`, "installed /usr/local/bin/bannin (bannin v1.9.0-rc.1 (go1.25.5, linux/amd64))\n"},
			{`say_binary v1.9.0-rc.1`, "reinstalled bannin v1.9.0-rc.1: /usr/local/bin/bannin differed from the release binary\n"},
			{`say_same`, "already at bannin v1.9.0-rc.1 and running: nothing replaced, nothing restarted\n"},
		} {
			if out, code := e.run(base + c.body); code != 0 || out != c.want {
				t.Errorf("%s: exit %d, %q; want %q", c.body, code, out, c.want)
			}
		}
		out, _ := e.run(base + "say_untouched")
		for _, want := range []string{"not touched", "/etc/bannin/config.yaml", "clients.d/", "/etc/bannin/tls/", "clients", "/var/lib/bannin/"} {
			if !strings.Contains(out, want) {
				t.Errorf("say_untouched: no %q in %q", want, out)
			}
		}
	})
	// The installation itself uses them: the version before replacing, the
	// untouched line only on an update of a configured server.
	b, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	script := string(b)
	for _, want := range []string{`PREV="$(binary_version /usr/local/bin/bannin)"`, `say_binary "$PREV"`,
		`[ -n "$PREV" ] && [ -f /etc/bannin/config.yaml ]; then` + "\n  say_untouched", "else\n  say_same\nfi"} {
		if !strings.Contains(script, want) {
			t.Errorf("install.sh does not have %q", want)
		}
	}
	if strings.Index(script, `PREV="$(binary_version`) > strings.Index(script, "mv -f /usr/local/bin/bannin.new") {
		t.Error("install.sh reads the previous version after replacing the binary")
	}
}

// numberedSteps splits text into its numbered items ("1. …" at the given
// indent, up to the next item): step number → text.
func numberedSteps(text, indent string) map[int]string {
	re := regexp.MustCompile(`(?m)^` + indent + `([0-9])\. `)
	idx := re.FindAllStringSubmatchIndex(text, -1)
	out := map[int]string{}
	for i, m := range idx {
		end := len(text)
		if i+1 < len(idx) {
			end = idx[i+1][0]
		}
		n, _ := strconv.Atoi(text[m[2]:m[3]])
		out[n] = text[m[0]:end]
	}
	return out
}

// section is the text of a README from the heading start up to the heading
// stop.
func section(t *testing.T, doc, text, start, stop string) string {
	t.Helper()
	i := strings.Index(text, start)
	if i < 0 {
		t.Fatalf("%s: no heading %q", doc, start)
	}
	j := strings.Index(text[i+len(start):], stop)
	if j < 0 {
		t.Fatalf("%s: no heading %q after %q", doc, stop, start)
	}
	return text[i : i+len(start)+j]
}

// The hint of a new installation numbers its steps as both quick starts of
// the README do (pinned and CA, English and Russian): the same command in
// the step of the same number, step 1 (the installation) done; the CA
// differences are named by the steps where the README makes them, and the
// config step names the choice of the mode.
func TestInstallHintStepsMatchReadme(t *testing.T) {
	read := func(p string) string {
		b, err := os.ReadFile(p) // #nosec G304 -- files of the repository
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	script := read("install.sh")
	hintText := section(t, "install.sh", script, "No config yet:", "\nEOF\n")
	hint := numberedSteps(hintText, "  ")
	markers := map[int][]string{
		2: {"bannin keygen -cert /etc/bannin/tls/agent.crt -key /etc/bannin/tls/agent.key"},
		3: {"install -o root -g bannin -m 0640 /etc/bannin/config.example", "/etc/bannin/config.yaml"},
		4: {"bannin egress"},
		5: {"runuser -u bannin -- bannin check", "systemctl enable --now bannin"},
		6: {"read_only: false", "systemctl reload bannin"},
		7: {"bannin client add", "bannin rejected"},
	}
	if len(hint) != len(markers) {
		t.Fatalf("install.sh: the hint has steps %v, want 2…7", sortedKeys(hint))
	}
	for n, ms := range markers {
		for _, m := range ms {
			if !strings.Contains(hint[n], m) {
				t.Errorf("install.sh: hint step %d has no %q:\n%s", n, m, hint[n])
			}
		}
	}
	for _, w := range []string{"tls.mode", "pinned", "client_ca_file"} {
		if !strings.Contains(hint[3], w) {
			t.Errorf("install.sh: the config step does not name the mode (%q):\n%s", w, hint[3])
		}
	}
	m := regexp.MustCompile(`-client-ca FILE\s+in step ([0-9]) and tls\.mode: ca in step ([0-9])`).FindStringSubmatch(hintText)
	if m == nil {
		t.Fatalf("install.sh: the hint does not say in which steps the CA path differs:\n%s", hintText)
	}
	caKey, caConf, _ := strings.Cut(m[1]+" "+m[2], " ")
	// The Russian README has the headings of the English one in the same
	// order: its sections are found by the position of the English ones.
	en := read("../README.md")
	enHeads := headings(en)
	pos := func(h string) int {
		i := slices.Index(enHeads, h)
		if i < 0 {
			t.Fatalf("README.md: no heading %q", h)
		}
		return i
	}
	pinnedAt, caAt, altAt := pos("## Quick start (pinned keys, no CA)"), pos("### Quick start: client certificate from a CA"), pos("### Alternative: CA mode")
	for _, path := range []string{"../README.md", "../README.ru.md"} {
		text := read(path)
		heads := headings(text)
		if len(heads) != len(enHeads) {
			t.Fatalf("%s: %d headings, README.md has %d", path, len(heads), len(enHeads))
		}
		doc := struct{ path, pinned, ca, alt string }{path, heads[pinnedAt], heads[caAt], heads[altAt]}
		pinned := numberedSteps(section(t, doc.path, text, doc.pinned, doc.ca), "")
		ca := numberedSteps(section(t, doc.path, text, doc.ca, doc.alt), "")
		if len(pinned) != 7 || len(ca) != 7 {
			t.Fatalf("%s: quick start steps %v, CA quick start steps %v; want 1…7 in both", doc.path, sortedKeys(pinned), sortedKeys(ca))
		}
		if !strings.Contains(pinned[1], "sh install.sh -S -v") {
			t.Errorf("%s: step 1 of the quick start is not the installation", doc.path)
		}
		for n, ms := range markers {
			for _, m := range ms {
				if !strings.Contains(pinned[n], m) {
					t.Errorf("%s: quick start step %d has no %q (the hint has it in step %d)", doc.path, n, m, n)
				}
			}
		}
		if !strings.Contains(pinned[3], "`pinned`") || !strings.Contains(pinned[3], "`ca`") {
			t.Errorf("%s: the config step of the quick start does not name the mode:\n%s", doc.path, pinned[3])
		}
		if !strings.Contains(ca[atoi(t, caKey)], "-client-ca") {
			t.Errorf("%s: the hint says -client-ca in step %s; that step of the CA quick start does not have it", doc.path, caKey)
		}
		if !strings.Contains(ca[atoi(t, caConf)], "mode: ca") {
			t.Errorf("%s: the hint says tls.mode: ca in step %s; that step of the CA quick start does not set it", doc.path, caConf)
		}
		// The CA quick start refers to the pinned steps by the same numbers.
		for n := 3; n <= 6; n++ {
			if !strings.Contains(ca[n], fmt.Sprintf("%d", n)) {
				t.Errorf("%s: CA quick start step %d does not refer to step %d of the quick start", doc.path, n, n)
			}
		}
	}
}

// headings are the "## " and "### " lines of a markdown text, in order.
func headings(text string) []string {
	return regexp.MustCompile(`(?m)^#{2,3} .*$`).FindAllString(text, -1)
}

func atoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func sortedKeys(m map[int]string) []int {
	var out []int
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// The hint of a new installation and the quick start of the README give the
// same commands: the config installed readable by the service, the check run
// as the service user with the default config path.
func TestInstallHintMatchesQuickStart(t *testing.T) {
	read := func(p string) string {
		b, err := os.ReadFile(p) // #nosec G304 -- files of the repository
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	script := read("install.sh")
	for _, doc := range []string{"../README.md", "../README.ru.md"} {
		readme := read(doc)
		for _, cmd := range []string{
			"install -o root -g bannin -m 0640 /etc/bannin/config.example", // .yaml or .ru.yaml
			"/etc/bannin/config.yaml",
			"runuser -u bannin -- bannin check",
			"bannin keygen -cert /etc/bannin/tls/agent.crt -key /etc/bannin/tls/agent.key",
			"systemctl enable --now bannin",
		} {
			if !strings.Contains(script, cmd) || !strings.Contains(readme, cmd) {
				t.Errorf("%q must be both in install.sh and in %s", cmd, doc)
			}
		}
		if strings.Contains(readme, "cp /etc/bannin/config.example") || strings.Contains(readme, "bannin check -config /etc/bannin/config.yaml") {
			t.Errorf("%s: the config is copied as root (unreadable for the service) or checked with the default path spelled out", doc)
		}
	}
	if strings.Contains(script, "cp /etc/bannin/config.example") || strings.Contains(script, "check -config") {
		t.Error("install.sh: cp of the example or check -config")
	}
}
