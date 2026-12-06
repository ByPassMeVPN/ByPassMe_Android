package main

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestNormalizeVKCookie(t *testing.T) {
	cases := map[string]string{
		"":                    "",
		"p=abc":               "",
		"remixsid=SID":        "remixsid=SID",
		"remixsid=SID; p=PPP": "remixsid=SID; p=PPP",
		" remixlang=0; remixsid = SID ;p=PPP; x=1": "remixsid=SID; p=PPP",
		"remixsid=; p=PPP":                         "",
		"remixsid=S\nX; p=PPP":                     "",
	}
	for in, want := range cases {
		if got := normalizeVKCookie(in); got != want {
			t.Errorf("normalizeVKCookie(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestVKCookieSafeResp(t *testing.T) {
	resp := map[string]interface{}{
		"data":  map[string]interface{}{"access_token": "SECRET1", "user_id": 1.0},
		"token": "SECRET2",
		"other": map[string]interface{}{"access_token": "SECRET3"},
	}
	s := vkCookieSafeResp(resp)
	for _, secret := range []string{"SECRET1", "SECRET2", "SECRET3"} {
		if strings.Contains(s, secret) {
			t.Fatalf("secret %s leaked: %s", secret, s)
		}
	}
}

func TestVKCookieAPIError(t *testing.T) {
	auth := map[string]interface{}{"error": map[string]interface{}{"error_code": 5.0, "error_msg": "User authorization failed"}}
	if err := vkCookieAPIError(auth); !errors.Is(err, errVKCookieRejected) {
		t.Fatalf("code 5 must be errVKCookieRejected, got %v", err)
	}
	call := map[string]interface{}{"error": map[string]interface{}{"error_code": 954.0, "error_msg": "bad link"}}
	if _, ok := asCallUnavailableError(vkCookieAPIError(call)); !ok {
		t.Fatalf("code 954 must be CallUnavailableError")
	}
	if vkCookieAPIError(map[string]interface{}{"response": 1.0}) != nil {
		t.Fatalf("no error expected")
	}
}

func TestSetVKCookie(t *testing.T) {
	defer setVKCookie("")
	if !setVKCookie("remixsid=A; p=B") || !vkCookieConfigured() {
		t.Fatal("cookie must be configured")
	}
	if setVKCookie("") || vkCookieConfigured() {
		t.Fatal("empty cookie must disable")
	}
}

func TestVKCallJoinLinkHash(t *testing.T) {
	for in, want := range map[string]string{
		"https://vk.com/call/join/AbC_d-1":         "AbC_d-1",
		"https://vk.ru/call/join/AbC_d-1?foo=bar": "AbC_d-1",
	} {
		if got := normalizeVKJoinHash(in); got != want {
			t.Errorf("normalizeVKJoinHash(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEnsureVKCallHashesKeepsGiven(t *testing.T) {
	setVKCookie("")
	got, err := ensureVKCallHashes(context.Background(), []string{"h1"})
	if err != nil || len(got) != 1 || got[0] != "h1" {
		t.Fatalf("ensureVKCallHashes = %v, %v", got, err)
	}
	got, err = ensureVKCallHashes(context.Background(), nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("без входа ничего не создаём: %v, %v", got, err)
	}
	if currentVKCallLink("orig") != "orig" {
		t.Fatal("без замены хеш не меняется")
	}
}
