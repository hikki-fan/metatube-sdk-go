package javdb

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/metatube-community/metatube-sdk-go/internal/envconfig"
)

const cookieCloudLegacyFixture = "U2FsdGVkX18BAgMEBQYHCP3X5ie1vx0F9EQM483GQnqRXnh7ACds9NbVTbYYcPfzNCeA0sv5BBWo8zMHEl3ZQ/Fe59TXk3KBkM+wzQMn41DaZX0NUUnA4SgjHjKyHg2ICgKW9qRObje+nOCwPomcyj9lZ3tfE76w+YAr0UqxBeXglb+YPnSIqd0LpYiDqcHVwQwQ+jvkYWzp9hsi58Dd0e1fJepgj3WjJtXkcFrZWxA3nzOWc7upXIOHJ4/HHtxIFnbGdjwMqSOjOVtlf1OY1oDTzsabb70QEZnSvFCw+ByX6IjHAlvc+hdjkWDbHA3/PSVELE6cqNgCcWI6JD5S/0azUdnU6gqzCL/5fnTM+5MP2og0deHEUVWG7yyLPloh"

const cookieCloudFixedFixture = "mMC74DKRghUinB7WUZ3LNQ8r9pC/Siaji+QUt+E3o5OUD7a5sxOF7XUyrJ4lsd/c4hPlZQmi85gRrAXeRVdKctPCKTG5tqOTjHMzZivyASiJmeU4Qx9oclIeQXPNWq0yz0EFwJTmH+l/S6JzbjWvxQ=="

func TestDecryptCookieCloudLegacy(t *testing.T) {
	for _, cryptoType := range []string{"", "legacy", "LEGACY", "aes-256-cbc", "crypto-js"} {
		plain, err := decryptCookieCloud(cookieCloudLegacyFixture, "test-uuid", "test-password", cryptoType)
		if err != nil {
			t.Fatalf("decrypt CookieCloud fixture (%q): %v", cryptoType, err)
		}
		var payload cookieCloudPayload
		if err := json.Unmarshal(plain, &payload); err != nil {
			t.Fatalf("decode decrypted payload (%q): %v", cryptoType, err)
		}
		if got := payload.CookieData[".javdb.com"][0].Value; got != "abc123" {
			t.Fatalf("unexpected cookie value (%q): %q", cryptoType, got)
		}
	}

	if _, err := decryptCookieCloud(cookieCloudLegacyFixture, "test-uuid", "test-password", "unknown"); err == nil || !strings.Contains(err.Error(), "unsupported CookieCloud crypto type") {
		t.Fatalf("expected unsupported CookieCloud crypto type error, got %v", err)
	}
}

func TestDecryptCookieCloudFixedAndUntypedFallback(t *testing.T) {
	for _, cryptoType := range []string{"aes-128-cbc-fixed", ""} {
		plain, err := decryptCookieCloud(cookieCloudFixedFixture, "fixed-uuid", "fixed-password", cryptoType)
		if err != nil {
			t.Fatalf("decrypt fixed CookieCloud fixture (%q): %v", cryptoType, err)
		}
		var payload cookieCloudPayload
		if err := json.Unmarshal(plain, &payload); err != nil {
			t.Fatalf("decode fixed payload (%q): %v", cryptoType, err)
		}
		if got := payload.CookieData[".javdb.com"][0].Value; got != "fixed123" {
			t.Fatalf("unexpected fixed cookie value (%q): %q", cryptoType, got)
		}
	}
}

func TestCookieCloudClientFetchesAndFiltersCookies(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/get/test-uuid" {
			t.Fatalf("unexpected CookieCloud path: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cookieCloudResponse{Encrypted: cookieCloudLegacyFixture})
	}))
	defer server.Close()

	client := &cookieCloudClient{
		host:       server.URL,
		uuid:       "test-uuid",
		password:   "test-password",
		httpClient: server.Client(),
	}
	cookies, err := client.fetchCookies()
	if err != nil {
		t.Fatalf("fetch CookieCloud cookies: %v", err)
	}
	if len(cookies) != 1 {
		t.Fatalf("expected one JavDB cookie, got %d", len(cookies))
	}
	if cookies[0].Name != "cf_clearance" || cookies[0].Domain != ".javdb.com" {
		t.Fatalf("unexpected cookie: %#v", cookies[0])
	}
	if !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie flags were not preserved: %#v", cookies[0])
	}
	if !cookies[0].Expires.Equal(time.Unix(1893456000, 0)) {
		t.Fatalf("cookie expiration was not preserved: %v", cookies[0].Expires)
	}
}

func TestCookieCloudDomainAllowed(t *testing.T) {
	for domain, want := range map[string]bool{
		"javdb.com":         true,
		".javdb.com":        true,
		"img.javdb.com":     true,
		"jdbstatic.com":     true,
		"cdn.jdbstatic.com": true,
		"example.com":       false,
		"javdb.com.evil":    false,
	} {
		if got := cookieCloudDomainAllowed(domain); got != want {
			t.Errorf("cookieCloudDomainAllowed(%q) = %v, want %v", domain, got, want)
		}
	}
}

func TestCookieCloudCookiesRejectsForeignAndExpiredEntries(t *testing.T) {
	cookies := cookieCloudCookies(map[string][]cookieCloudCookie{
		"javdb.com": {
			{Name: "active", Value: "ok", Domain: ".javdb.com"},
			{Name: "expired", Value: "old", Domain: ".javdb.com", ExpirationDate: float64(time.Now().Add(-time.Hour).Unix())},
			{Name: "foreign", Value: "nope", Domain: ".example.com"},
		},
	})
	if len(cookies) != 1 || cookies[0].Name != "active" {
		t.Fatalf("unexpected filtered cookies: %#v", cookies)
	}
}

func TestJavDBCookieCloudConfigValidation(t *testing.T) {
	newConfig := func(values map[string]string) *envconfig.Config {
		config := envconfig.NewConfig()
		for key, value := range values {
			config.Set(key, value)
		}
		return config
	}

	if err := New().SetConfig(newConfig(map[string]string{"cookiecloud_host": "https://cookiecloud.example"})); err == nil {
		t.Fatal("expected missing CookieCloud credentials to fail")
	}
	if err := New().SetConfig(newConfig(map[string]string{
		"cookiecloud_host":     "ftp://cookiecloud.example",
		"cookiecloud_uuid":     "uuid",
		"cookiecloud_password": "password",
	})); err == nil {
		t.Fatal("expected non-HTTP CookieCloud URL to fail")
	}
	if err := New().SetConfig(newConfig(map[string]string{
		"cookiecloud_host":             "https://cookiecloud.example",
		"cookiecloud_uuid":             "uuid",
		"cookiecloud_password":         "password",
		"cookiecloud_refresh_interval": "500ms",
	})); err == nil {
		t.Fatal("expected too-short CookieCloud refresh interval to fail")
	}
}

func TestJavDBCookieCloudRefreshIsCached(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cookieCloudResponse{Encrypted: cookieCloudLegacyFixture})
	}))
	defer server.Close()

	config := envconfig.NewConfig()
	config.Set("cookiecloud_host", server.URL)
	config.Set("cookiecloud_uuid", "test-uuid")
	config.Set("cookiecloud_password", "test-password")
	jdb := New()
	if err := jdb.SetConfig(config); err != nil {
		t.Fatalf("configure CookieCloud: %v", err)
	}
	jdb.cookieCloudHTTPClient = server.Client()
	if err := jdb.ensureCookieCloudCookies(); err != nil {
		t.Fatalf("first CookieCloud refresh: %v", err)
	}
	if err := jdb.ensureCookieCloudCookies(); err != nil {
		t.Fatalf("cached CookieCloud refresh: %v", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("expected one CookieCloud request while cached, got %d", got)
	}
}

func encryptCookieCloudFixedForTest(t *testing.T, plain []byte, uuid, password string) string {
	t.Helper()
	keyPassword := md5Hex(uuid + "-" + password)[:16]
	block, err := aes.NewCipher([]byte(keyPassword))
	if err != nil {
		t.Fatalf("new AES cipher: %v", err)
	}
	padLen := aes.BlockSize - (len(plain) % aes.BlockSize)
	padded := append(append([]byte(nil), plain...), bytes.Repeat([]byte{byte(padLen)}, padLen)...)
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, make([]byte, aes.BlockSize)).CryptBlocks(out, padded)
	return base64.StdEncoding.EncodeToString(out)
}

func TestCookieFingerprintV1Vectors(t *testing.T) {
	vectors := []struct {
		id        string
		inputJSON string
		wantHash  string
	}{
		{
			id:        "V1_dot_case_normalization",
			inputJSON: `[{"domain":".JaVdB.CoM","path":"/","name":"_jdb_session","hostOnly":false,"value":"abc123","expirationDate":1999999999}]`,
			wantHash:  "2ad884c6d06f4d8c5601ed368c557bc90839b4312824233c84303c98b90167a0",
		},
		{
			id:        "V2_unordered_and_dedup",
			inputJSON: `[{"domain":"javdb.com","path":"/v","name":"b_tok","hostOnly":true,"value":"v2"},{"domain":".javdb.com","path":"/","name":"a_tok","hostOnly":false,"value":"v1"},{"domain":".JAVDB.COM","path":"/","name":"a_tok","hostOnly":false,"value":"v1","secure":true}]`,
			wantHash:  "9664e073acac2b1786bc520d5516b08aa8ffa792c59fcd6aaf8bba20158ac904",
		},
		{
			id:        "V3_empty_path_and_omitted_hostOnly",
			inputJSON: `[{"domain":"javdb.com","path":"","name":"sid","value":"h1"},{"domain":".javdb.com","name":"sid","value":"h2"}]`,
			wantHash:  "8f0dfbe7a6e5e23937ae12cb32da06cc2a980a54002860581f6fc56328fed623",
		},
		{
			id:        "V4_special_html_unicode_and_ignored_expiry",
			inputJSON: `[{"domain":"javdb.com","path":"/","name":"u_cookie","hostOnly":true,"value":"a<b&c>d=\"中文\"\u2028x","expirationDate":1,"httpOnly":true,"sameSite":"lax"}]`,
			wantHash:  "aa6f649e25af60e0282a0a0cfde761d308aad8ad7370a651dc6fa0270da90494",
		},
		{
			id:        "V5_same_name_diff_path",
			inputJSON: `[{"domain":"javdb.com","path":"/users","name":"tok","hostOnly":true,"value":"sub_val"},{"domain":"javdb.com","path":"/","name":"tok","hostOnly":true,"value":"root_val"}]`,
			wantHash:  "063b92572828c55dd49cf6813c1496db027c127505e18524a29b398434714821",
		},
	}

	for _, tc := range vectors {
		t.Run(tc.id, func(t *testing.T) {
			var entries []cookieCloudCookie
			if err := json.Unmarshal([]byte(tc.inputJSON), &entries); err != nil {
				t.Fatalf("unmarshal vector JSON: %v", err)
			}
			got, err := CookieFingerprintV1FromList(entries, "https://javdb.com")
			if err != nil {
				t.Fatalf("CookieFingerprintV1FromList(%s) error: %v", tc.id, err)
			}
			if got != tc.wantHash {
				t.Fatalf("%s mismatch:\ngot:  %s\nwant: %s", tc.id, got, tc.wantHash)
			}
		})
	}
}

func TestCookieFingerprintV1RejectsConflictAndPreservesWhitespace(t *testing.T) {
	hostTrue := true
	_, err := CookieFingerprintV1FromList([]cookieCloudCookie{
		{Domain: "javdb.com", Path: "/", Name: "sid", HostOnly: &hostTrue, Value: "v1"},
		{Domain: "JAVDB.COM", Path: "/", Name: "sid", HostOnly: &hostTrue, Value: "v2"},
	}, "https://javdb.com")
	if !errors.Is(err, ErrCookieCloudFingerprintConflict) {
		t.Fatalf("expected ErrCookieCloudFingerprintConflict, got %v", err)
	}

	// 禁止 Trim value：带空格的值与去空格的值应产生不同指纹。
	fpA, err := CookieFingerprintV1FromList([]cookieCloudCookie{
		{Domain: "javdb.com", Path: "/", Name: "sid", Value: " val "},
	}, "https://javdb.com")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	fpB, err := CookieFingerprintV1FromList([]cookieCloudCookie{
		{Domain: "javdb.com", Path: "/", Name: "sid", Value: "val"},
	}, "https://javdb.com")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if fpA == fpB {
		t.Fatalf("expected whitespace in cookie value to affect fingerprint")
	}

	// 非当前原站（如子域或其它镜像站）应被忽略。
	_, err = CookieFingerprintV1FromList([]cookieCloudCookie{
		{Domain: "img.javdb.com", Path: "/", Name: "sid", Value: "v1"},
		{Domain: "javdb522.com", Path: "/", Name: "sid", Value: "v2"},
	}, "https://javdb.com")
	if !errors.Is(err, ErrCookieCloudOwnershipInvalid) {
		t.Fatalf("expected ErrCookieCloudOwnershipInvalid for foreign domain, got %v", err)
	}
}

func TestCookieCloudFetchSnapshotClassification(t *testing.T) {
	const (
		testUUID = "secret-uuid-123456"
		testPass = "secret-pass-654321"
	)

	makeServer := func(handler http.HandlerFunc) *cookieCloudClient {
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		return &cookieCloudClient{
			host:       srv.URL,
			uuid:       testUUID,
			password:   testPass,
			httpClient: srv.Client(),
		}
	}

	t.Run("unavailable_and_sanitized_error", func(t *testing.T) {
		client := makeServer(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusBadGateway)
		})
		_, err := client.fetchSnapshot(context.Background(), "https://javdb.com")
		if !errors.Is(err, ErrCookieCloudUnavailable) {
			t.Fatalf("expected ErrCookieCloudUnavailable, got %v", err)
		}
		if strings.Contains(err.Error(), testUUID) || strings.Contains(err.Error(), testPass) {
			t.Fatalf("error leaked sensitive credentials: %v", err)
		}
	})

	t.Run("decrypt_failed", func(t *testing.T) {
		client := makeServer(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(cookieCloudResponse{
				Encrypted:  encryptCookieCloudFixedForTest(t, []byte(`{"cookie_data":{}}`), testUUID, "wrong-pass"),
				CryptoType: "aes-128-cbc-fixed",
			})
		})
		_, err := client.fetchSnapshot(context.Background(), "https://javdb.com")
		if !errors.Is(err, ErrCookieCloudDecryptFailed) {
			t.Fatalf("expected ErrCookieCloudDecryptFailed, got %v", err)
		}
	})

	t.Run("ownership_invalid_marker", func(t *testing.T) {
		plain := []byte(`{"autofilm":"wrong-marker","cookie_data":{"javdb.com":[{"domain":".javdb.com","path":"/","name":"_jdb_session","value":"abc","expirationDate":1999999999}]}}`)
		client := makeServer(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(cookieCloudResponse{
				Encrypted:  encryptCookieCloudFixedForTest(t, plain, testUUID, testPass),
				CryptoType: "aes-128-cbc-fixed",
			})
		})
		_, err := client.fetchSnapshot(context.Background(), "https://javdb.com")
		if !errors.Is(err, ErrCookieCloudOwnershipInvalid) {
			t.Fatalf("expected ErrCookieCloudOwnershipInvalid, got %v", err)
		}
	})

	t.Run("ownership_invalid_domain_mismatch", func(t *testing.T) {
		plain := []byte(`{"autofilm":"javdb-origin-v1","cookie_data":{"javdb522.com":[{"domain":".javdb522.com","path":"/","name":"_jdb_session","value":"abc","expirationDate":1999999999}]}}`)
		client := makeServer(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(cookieCloudResponse{
				Encrypted:  encryptCookieCloudFixedForTest(t, plain, testUUID, testPass),
				CryptoType: "aes-128-cbc-fixed",
			})
		})
		_, err := client.fetchSnapshot(context.Background(), "https://javdb.com")
		if !errors.Is(err, ErrCookieCloudOwnershipInvalid) {
			t.Fatalf("expected ErrCookieCloudOwnershipInvalid, got %v", err)
		}
	})

	t.Run("dedicated_all_expired_preserves_fingerprint", func(t *testing.T) {
		plain := []byte(`{"autofilm":"javdb-origin-v1","cookie_data":{".javdb.com":[{"domain":".JaVdB.CoM","path":"/","name":"_jdb_session","hostOnly":false,"value":"abc123","expirationDate":1}]}}`)
		client := makeServer(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(cookieCloudResponse{
				Encrypted:  encryptCookieCloudFixedForTest(t, plain, testUUID, testPass),
				CryptoType: "aes-128-cbc-fixed",
			})
		})
		snap, err := client.fetchSnapshot(context.Background(), "https://javdb.com")
		if !errors.Is(err, ErrCookieCloudCookiesExpired) {
			t.Fatalf("expected ErrCookieCloudCookiesExpired, got %v", err)
		}
		if snap == nil || !snap.Dedicated || !snap.AllExpired {
			t.Fatalf("expected dedicated all-expired snapshot, got %#v", snap)
		}
		const wantV1 = "2ad884c6d06f4d8c5601ed368c557bc90839b4312824233c84303c98b90167a0"
		if snap.Fingerprint != wantV1 {
			t.Fatalf("expected pre-expiry fingerprint %s, got %s", wantV1, snap.Fingerprint)
		}
	})
}
