// Package deploy holds the files installed on a VPN server; its tests run
// the functions of install.sh (download, signature check) in a shell with
// stand-ins for curl and cosign. Nothing is installed.
package deploy

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	if !strings.Contains(s, "install.sh -v 1.2.3") || !strings.Contains(s, "makes the signature mandatory") || strings.Contains(s, "set -eu") {
		t.Fatalf("usage:\n%s", s)
	}
}
