// Command slowserver is the HTTPS destination of the clients that keep
// their tunnels in the daemonset step of hack/e2e-k3d.sh (#90, #94): a
// server that answers as the ones seen in production do, so that a client
// has a request in flight all the time.
//
//	slowserver [-addr :443] [-log FILE]
//
// HTTP/2 and HTTP/1.1 over TLS (a self-signed certificate made at start;
// the clients do not verify it). The server sends a PING on a connection
// that has been quiet for a second (a long poll), as servers that keep
// their connections alive do.
//
//	GET  /slow           answers in 1.1–1.9 s (a client that asks once a
//	                     second has its next request due when the answer
//	                     comes), a body of 100–6000 bytes;
//	GET  /poll?hold=S    a long poll: answers after S seconds (default 5),
//	                     a small JSON body;
//	POST /upload         reads the body, answers 0.3–1.9 s later with its
//	                     size.
//
// Every request is logged with its protocol and duration (-log).
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	mrand "math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

func main() {
	addr := flag.String("addr", ":443", "listen address")
	logFile := flag.String("log", "", "log file (default: stderr)")
	flag.Parse()
	if *logFile != "" {
		f, err := os.OpenFile(*logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			log.Fatal(err)
		}
		log.SetOutput(f)
	}
	cert, err := selfSigned()
	if err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /slow", func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(between(1100, 1900))
		_, _ = w.Write([]byte(strings.Repeat("x", 100+mrand.IntN(5900)))) //nolint:gosec // test data
	})
	mux.HandleFunc("GET /poll", func(w http.ResponseWriter, r *http.Request) {
		hold := 5 * time.Second
		if s, err := strconv.ParseFloat(r.URL.Query().Get("hold"), 64); err == nil && s > 0 && s <= 120 {
			hold = time.Duration(s * float64(time.Second))
		}
		select {
		case <-time.After(hold):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"ok":true,"result":[{"update_id":%d}]}`, time.Now().UnixNano())
	})
	mux.HandleFunc("POST /upload", func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		time.Sleep(between(300, 1900))
		_, _ = fmt.Fprintf(w, "%d\n", n)
	})
	srv := &http.Server{
		Addr: *addr,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			mux.ServeHTTP(w, r)
			log.Printf("%s %s %s %s %.3fs", r.RemoteAddr, r.Proto, r.Method, r.URL.RequestURI(), time.Since(start).Seconds())
		}),
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
		ReadHeaderTimeout: 10 * time.Second,
		HTTP2:             &http.HTTP2Config{SendPingTimeout: time.Second, PingTimeout: 10 * time.Second},
	}
	log.Printf("listening on %s", *addr)
	log.Fatal(srv.ListenAndServeTLS("", ""))
}

// between is a random duration of lo to hi milliseconds.
func between(lo, hi int) time.Duration {
	return time.Duration(lo+mrand.IntN(hi-lo+1)) * time.Millisecond //nolint:gosec // test timing
}

func selfSigned() (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "slowserver"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}
