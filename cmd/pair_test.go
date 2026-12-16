package cmd

import (
	"maps"
	"testing"
)

func TestParseGoogleCookiesInputJSON(t *testing.T) {
	cookies, err := parseGoogleCookiesInput(`{"SID":"sid-value","SAPISID":"sap-value"}`)
	if err != nil {
		t.Fatalf("parseGoogleCookiesInput(): %v", err)
	}
	if cookies["SID"] != "sid-value" || cookies["SAPISID"] != "sap-value" {
		t.Fatalf("unexpected cookies: %#v", cookies)
	}
}

func TestParseGoogleCookiesInputCurl(t *testing.T) {
	curl := `curl 'https://messages.google.com/web/config' -H 'Cookie: SID=sid-value; SAPISID=sap-value'`
	cookies, err := parseGoogleCookiesInput(curl)
	if err != nil {
		t.Fatalf("parseGoogleCookiesInput(): %v", err)
	}
	if cookies["SID"] != "sid-value" || cookies["SAPISID"] != "sap-value" {
		t.Fatalf("unexpected cookies: %#v", cookies)
	}
}

func TestParseGoogleCookiesInputCurlCookieOption(t *testing.T) {
	cookies, err := parseGoogleCookiesInput(`curl 'https://messages.google.com/web/config' -b 'SID=test-only; SAPISID=also-test-only'`)
	if err != nil {
		t.Fatal(err)
	}
	if cookies["SID"] != "test-only" || cookies["SAPISID"] != "also-test-only" {
		t.Fatalf("unexpected cookies: %#v", cookies)
	}
}

func TestParseGoogleCookiesInputList(t *testing.T) {
	cookies, err := parseGoogleCookiesInput(` [
		{"name": "SID", "value": "sid-value", "domain": ".google.com", "hostOnly": false, "expirationDate": 1800000000.5},
		{"name": "OSID", "value": "osid-value", "domain": "messages.google.com", "hostOnly": true},
		{"name": "SAPISID", "value": "sap-value"},
		{"name": "SID", "value": "video", "domain": ".youtube.com"},
		{"name": "SID", "value": "lookalike", "domain": "notgoogle.com"},
		{"name": "LSID", "value": "accounts", "domain": "accounts.google.com"}
	]`)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"SID": "sid-value", "OSID": "osid-value", "SAPISID": "sap-value"}
	if !maps.Equal(cookies, want) {
		t.Fatalf("cookies = %#v, want %#v", cookies, want)
	}
}

func TestParseGoogleCookiesInputListWithoutGoogleCookies(t *testing.T) {
	for _, input := range []string{`[]`, `[{"name": "SID", "value": "video", "domain": ".youtube.com"}]`, `[{"name": "SID"`} {
		if cookies, err := parseGoogleCookiesInput(input); err == nil {
			t.Errorf("parseGoogleCookiesInput(%s) = %#v, want an error", input, cookies)
		}
	}
}
