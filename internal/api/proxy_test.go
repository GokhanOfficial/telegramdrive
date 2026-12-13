package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
)

const proxyPath = "/api/admin/telegram/proxy"

func TestProxyAdmin(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		cfg := &config.Config{}
		cfg.Runtime.BackupHours = 0
		h, admin := phase1API(t, database, cfg)
		other := storageOtherUser(t, h, admin)
		for _, method := range []string{"GET", "PUT"} {
			phase1Request(t, h, other, method, proxyPath, "{}", 403, "forbidden")
		}
		req := httptest.NewRequest("PUT", proxyPath, strings.NewReader(`{"type":"none"}`))
		req.AddCookie(admin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 403 {
			t.Fatalf("without CSRF: %d", w.Code)
		}
		const secret = "0123456789abcdef0123456789abcdef"
		check := func(body, kind string, password, mt bool) {
			t.Helper()
			method := "PUT"
			if body == "" {
				method = "GET"
			}
			out := phase1Request(t, h, admin, method, proxyPath, body, 200, "").Body
			var v map[string]any
			if json.Unmarshal(out.Bytes(), &v) != nil || len(v) != 8 ||
				v["type"] != kind || v["has_password"] != password || v["has_secret"] != mt ||
				v["locked"] != false || v["source"] != nil ||
				strings.Contains(out.String(), secret) || strings.Contains(out.String(), "testpass") {
				t.Fatal("invalid or unmasked proxy response")
			}
			if kind == "none" && (v["host"] != "" || v["port"] != float64(0) || v["username"] != "") {
				t.Fatal("stale fields")
			}
		}
		check("", "none", false, false)
		check(`{"type":"socks5","host":"proxy.example","port":1080,"username":"u","password":"testpass"}`, "socks5", true, false)
		check(`{"type":"socks5","host":"proxy.example","port":8080,"username":"u","password":""}`, "socks5", true, false)
		loaded, err := (&server{config: cfg, db: database}).loadProxy()
		if err != nil || loaded.Password != "testpass" || loaded.Port != 8080 {
			t.Fatal("stored password lost")
		}
		check(`{"type":"socks5","host":"proxy.example","port":1080,"clear_password":true}`, "socks5", false, false)
		check(`{"type":"mtproxy","host":"proxy.example","port":443,"secret":"`+secret+`","password":"testpass"}`, "mtproxy", false, true)
		check(`{"type":"mtproxy","host":"proxy.example","port":8443}`, "mtproxy", false, true)
		for _, bad := range []string{
			`{}`,
			`{"type":"http"}`,
			`{"type":"socks5","port":1080}`,
			`{"type":"socks5","host":"https://host","port":1080}`,
			`{"type":"socks5","host":"a b","port":1}`,
			`{"type":"socks5","host":"a","port":65536}`,
			`{"type":"mtproxy","host":"a","port":1,"secret":"bad"}`,
			`{"type":"mtproxy","host":"a","port":1,"clear_secret":true}`,
		} {
			phase1Request(t, h, admin, "PUT", proxyPath, bad, 400, "invalid_setting")
		}
		check("", "mtproxy", false, true)
		restarted := &server{config: cfg, db: database}
		restarted.initProxy(nil)
		if restarted.proxy.Secret != secret || restarted.proxy.Port != 8443 || restarted.proxy.Password != "" {
			t.Fatal("MTProxy configuration not restored")
		}
		if strings.Contains(phase1Request(t, h, admin, "GET", "/api/admin/settings", "", 200, "").Body.String(), secret) {
			t.Fatal("secret leaked through settings")
		}
		check(`{"type":"none","host":"old","port":1,"username":"old"}`, "none", false, false)
		loaded, err = (&server{config: cfg, db: database}).loadProxy()
		if err != nil || loaded.Secret != "" || loaded.Password != "" {
			t.Fatal("credentials retained")
		}
	})
}

func TestProxyLocked(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		t.Setenv("TELEGRAMDRIVE_TELEGRAM_PROXY_TYPE", "none")
		cfg, err := config.Load("")
		if err != nil {
			t.Fatal(err)
		}
		cfg.Runtime.BackupHours = 0
		h, admin := phase1API(t, database, cfg)
		out := phase1Request(t, h, admin, "GET", proxyPath, "", 200, "").Body.String()
		if !strings.Contains(out, `"locked":true`) || !strings.Contains(out, `"source":"env"`) {
			t.Fatal("missing lock source")
		}
		phase1Request(t, h, admin, "PUT", proxyPath, `{"type":"none"}`, 409, "locked_setting")
	})
}
