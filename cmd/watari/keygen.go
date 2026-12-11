package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/ifZenElse-team/watari/bannin/client"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// runKeygen is `watari controller keygen`: the controller's own key pair for
// talking to bannin agents without a certificate authority (an agent in
// pinned or mixed mode pins its fingerprint). The private key is 0600, the
// certificate is self-signed without expiry; existing files are overwritten
// only with -force. Only the public key fingerprint (sha256:…) is printed:
// it goes to clients[].public_key_sha256 of the agents. A wrapper around
// client.WriteKeyPair.
func runKeygen(args []string, global string, out, errOut io.Writer) int {
	langFlag, lang := oneOffLang(args, global)
	c := &cli{lang: lang, stdout: out, stderr: errOut}
	fs := c.flags("watari controller keygen")
	cert := fs.String("cert", "", i18n.T(c.lang, "flag.cert"))
	key := fs.String("key", "", i18n.T(c.lang, "flag.key"))
	name := fs.String("name", "egress-controller", i18n.T(c.lang, "flag.name"))
	alg := fs.String("alg", client.AlgEd25519, i18n.T(c.lang, "flag.alg"))
	force := fs.Bool("force", false, i18n.T(c.lang, "flag.force"))
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !c.checkLangFlag(langFlag) {
		return 2
	}
	if *cert == "" || *key == "" || fs.NArg() > 0 {
		c.say(errOut, i18n.M("cli.keygen.usage"))
		return 2
	}
	pin, err := client.WriteKeyPair(*cert, *key, client.KeygenOptions{Name: *name, Usage: client.UsageClient, Algorithm: *alg}, *force)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "keygen:", c.text(err))
		return 1
	}
	_, _ = fmt.Fprintln(out, pin.String())
	c.say(errOut, i18n.M("cli.keygen.written", "cert", *cert, "key", *key))
	return 0
}

// runFingerprint is `watari controller fingerprint FILE…`: the public key
// fingerprint of a certificate, a public or a private PEM key (as `peers
// fingerprint`); a private key is never printed. -lang may come before the
// files.
func runFingerprint(args []string, global string, out, errOut io.Writer) int {
	langFlag := global
	var files []string
	for i := 0; i < len(args); i++ {
		a := strings.TrimLeft(args[i], "-")
		switch {
		case !strings.HasPrefix(args[i], "-") || len(files) > 0:
			files = append(files, args[i])
		case a == "lang" && i+1 < len(args):
			langFlag = args[i+1]
			i++
		case strings.HasPrefix(a, "lang="):
			langFlag = strings.TrimPrefix(a, "lang=")
		default:
			files = append(files, args[i])
		}
	}
	c := &cli{lang: commandLang(langFlag, "", false), stdout: out, stderr: errOut}
	if !c.checkLangFlag(langFlag) {
		return 2
	}
	if len(files) == 0 {
		c.say(errOut, i18n.M("cli.fingerprint.usage"))
		return 2
	}
	code := 0
	for _, f := range files {
		pin, err := client.FingerprintFile(f)
		if err != nil {
			_, _ = fmt.Fprintln(errOut, "fingerprint:", c.text(err))
			code = 1
			continue
		}
		if len(files) > 1 {
			_, _ = fmt.Fprintf(out, "%s  %s\n", pin, f)
		} else {
			_, _ = fmt.Fprintln(out, pin)
		}
	}
	return code
}
