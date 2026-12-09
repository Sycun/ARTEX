package config

import (
	"strings"
	"testing"
)

func TestRedactEscapedAndMalformedPasswords(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"quoted apostrophe", `host=localhost password='pa\'ss' dbname=d`, `host=localhost password=**** dbname=d`},
		{"unquoted space", `host=localhost password=pa\ ss dbname=d`, `host=localhost password=**** dbname=d`},
		{"escaped backslash", `password='pa\\ss' host=localhost`, `password=**** host=localhost`},
		{"escaped quote", `password="pa\"ss" host=localhost`, `password=**** host=localhost`},
		{"unterminated quoted password", `password='pa ss dbname=d`, `password=****`},
		{"trailing escape", `password=pa\`, `password=****`},
		{"multiple passwords", `password='one\'suffix' password=two\ suffix host=h`, `password=**** password=**** host=h`},
		{"opaque URL", `postgres:user:secret@host`, `postgres:[redacted]`},
		{"opaque URL query", `postgresql:user:secret@host?password=more`, `postgresql:[redacted]`},
		{"malformed url bad percent escape", `postgres://artex:p%ssSecret@db:5432/artex`, `postgres://[redacted]`},
		{"malformed postgresql url bad port", `postgresql://artex:TopSecret!@db:badport/artex`, `postgres://[redacted]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Redact(tc.in); got != tc.want {
				t.Fatalf("Redact(%q) = %q; want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestRedactTokenUserinfoFragmentAndKeys(t *testing.T) {
	exact := []struct{ name, in, want string }{
		{"token-only userinfo", "postgres://s3cr3ttoken@db.example:5432/app?sslmode=require", "postgres://%2A%2A%2A%2A@db.example:5432/app?sslmode=require"},
		{"token-only userinfo, https", "https://ghp_xxx@github.com/x", "https://%2A%2A%2A%2A@github.com/x"},
		{"user name kept beside a password", "postgres://u:pw@db.example/app", "postgres://u:%2A%2A%2A%2A@db.example/app"},
		{"access_token fragment", "https://app.example/cb#access_token=abc123&token_type=bearer", "https://app.example/cb#access_token=****&token_type=bearer"},
		{"plain fragment", "https://app.example/docs#section-2", "https://app.example/docs#section-2"},
		{"pgpassword keyword", "host=db.example port=5432 dbname=app pgpassword=pgsecret", "host=db.example port=5432 dbname=app pgpassword=****"},
		{"auth keyword", "host=db.example auth=tok3n dbname=app", "host=db.example auth=**** dbname=app"},
		{"split userinfo fails closed", "postgres://u:p@ss#secret@localhost:5432/d", "postgres://[redacted]"},
		{"malformed query fails closed", "postgres://localhost/d?password=50%off&sslmode=require", "postgres://[redacted]"},
	}
	for _, tc := range exact {
		t.Run(tc.name, func(t *testing.T) {
			if got := Redact(tc.in); got != tc.want {
				t.Fatalf("Redact(%q) = %q; want %q", tc.in, got, tc.want)
			}
		})
	}
	got := Redact("postgres://db.example/app?sslmode=require&token=t0k")
	if strings.Contains(got, "t0k") || !strings.Contains(got, "sslmode=require") {
		t.Fatalf("token query leaked or dropped sslmode: %q", got)
	}
}
