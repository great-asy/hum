// Command oidc-dev-issuer runs a minimal OpenID Connect issuer for humd's
// person login (#266) in development and on demo deployments: discovery,
// JWKS, an authorization endpoint that signs in a synthetic user at once,
// and a token endpoint (authorization code + PKCE S256, RS256 ID tokens
// with a key made at start, so restarting it invalidates nothing in humd
// but in-flight logins).
//
// It only serves the synthetic users named on the command line. Never put
// it in front of real accounts.
//
//	go run ./tools/oidc-dev-issuer -listen 127.0.0.1:9400 \
//	    -issuer http://127.0.0.1:9400 -client-id hum -users alice,bob
//
// then start humd with
//
//	HUM_OIDC_ISSUER=http://127.0.0.1:9400 HUM_OIDC_CLIENT_ID=hum \
//	HUM_OIDC_TEMPLATES_FILE=templates.yaml humd serve
//
// The first user signs in unless the authorization request carries
// login_hint=<user>; prompt=deny answers error=access_denied.
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/airingursb/hum/tools/oidc-dev-issuer/issuer"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:9400", "listen address")
	iss := flag.String("issuer", "", "public issuer URL (iss); default http://<listen>")
	clientID := flag.String("client-id", "hum", "the one client_id (humd's HUM_OIDC_CLIENT_ID)")
	secretFile := flag.String("client-secret-file", "", "file holding the client secret; empty = public client")
	users := flag.String("users", "alice", "comma-separated synthetic usernames (preferred_username)")
	domain := flag.String("email-domain", "example.com", "domain of the synthetic users' verified email")
	redirects := flag.String("redirect-uris", "", "comma-separated allowed redirect_uri values; empty = any http(s) URL")
	flag.Parse()

	if *iss == "" {
		*iss = "http://" + *listen
	}
	secret := ""
	if *secretFile != "" {
		b, err := os.ReadFile(*secretFile)
		if err != nil {
			log.Fatal(err)
		}
		secret = strings.TrimSpace(string(b))
	}
	var us []issuer.User
	for _, n := range strings.Split(*users, ",") {
		if n = strings.TrimSpace(n); n != "" {
			us = append(us, issuer.User{Username: n, Name: strings.ToUpper(n[:1]) + n[1:], Email: n + "@" + *domain, EmailVerified: true})
		}
	}
	var rs []string
	for _, r := range strings.Split(*redirects, ",") {
		if r = strings.TrimSpace(r); r != "" {
			rs = append(rs, r)
		}
	}
	s, err := issuer.New(issuer.Config{Issuer: *iss, ClientID: *clientID, ClientSecret: secret, RedirectURIs: rs, Users: us})
	if err != nil {
		log.Fatal(err)
	}
	for _, u := range s.Users() {
		fmt.Printf("user %s sub=%s email=%s\n", u.Username, u.Subject, u.Email)
	}
	fmt.Printf("issuer %s listening on %s\n", *iss, *listen)
	srv := &http.Server{Addr: *listen, Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
