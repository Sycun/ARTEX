package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/Autumn-27/artex/config"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/enterprise"
	"github.com/Autumn-27/artex/server"
)

func runBootstrapAdmin(args []string) int {
	fs := flag.NewFlagSet("bootstrap-admin", flag.ContinueOnError)
	subject := fs.String("subject", "", "exact OIDC subject of the first platform administrator")
	oldIssuer := fs.String("replace-issuer", "", "current issuer of an unused grant to correct")
	oldSubject := fs.String("replace-subject", "", "current subject of an unused grant to correct")
	name := fs.String("name", "", "verified administrator display name")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return 2
	}
	issuer := os.Getenv("ARTEX_OIDC_ISSUER")
	if os.Getenv("ARTEX_ENTERPRISE") != "1" || os.Getenv("ARTEX_DEMO_IDP") == "1" || issuer == "" || *subject == "" || *name == "" {
		fmt.Fprintln(os.Stderr, "请配置正式企业 OIDC，并指定 -subject 和 -name")
		return 2
	}
	if err := server.ValidateBootstrapIdentity(issuer, os.Getenv("ARTEX_OIDC_CLIENT_ID"), *subject); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if (*oldIssuer == "") != (*oldSubject == "") {
		fmt.Fprintln(os.Stderr, "更正时必须同时提供 -replace-issuer 和 -replace-subject")
		return 2
	}
	dsn, _, err := config.PostgresDSN()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	pg, err := db.Open(dsn)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer pg.Close()
	svc := enterprise.Service{DB: pg.DB}
	if *oldIssuer != "" {
		err = svc.CorrectBootstrapAdmin(context.Background(), enterprise.OIDCIdentity{Issuer: *oldIssuer, Subject: *oldSubject}, enterprise.OIDCIdentity{Issuer: issuer, Subject: *subject}, *name)
	} else {
		err = svc.BootstrapAdmin(context.Background(), issuer, *subject, *name)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println("管理员身份已预置，请使用指定的企业 SSO 账号登录。")
	return 0
}
