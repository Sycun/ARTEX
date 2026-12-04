package server

import (
	"testing"
)

func TestLLMProbeRefusesNonPublicTargets(t *testing.T) {
	s := &Server{}
	for _, raw := range []string{
		"http://169.254.169.254/latest",
		"http://0.0.0.1/",
		"http://127.0.0.1:9/",
		"http://10.1.2.3/",
		"socks5://127.0.0.1:1080",
	} {
		if err := s.guardLLMProbeURL(t.Context(), raw); err == nil && raw[:6] != "socks5" {
			t.Errorf("%s accepted", raw)
		}
	}
	if err := refuseLLMSocks("socks5://127.0.0.1:1080"); err == nil {
		t.Fatal("socks proxy accepted")
	}
	for _, raw := range []string{"http://203.0.113.7/v1", "http://127.0.0.1:11434/v1", "https://api.example.com"} {
		if raw == "https://api.example.com" {
			continue
		}
		if err := s.guardLLMProbeURL(t.Context(), raw); err != nil {
			t.Errorf("%s refused: %v", raw, err)
		}
	}
	s.allowLoopbackModels = true
	if err := s.guardLLMProbeURL(t.Context(), "http://127.0.0.1:9/"); err != nil {
		t.Fatalf("loopback test server refused: %v", err)
	}
}
