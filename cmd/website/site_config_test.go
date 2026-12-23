package main

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

func validSiteConfig() Config {
	return Config{
		SiteURL: "https://status.example/", OperatorURL: "https://operator.example",
		TermsURL: "https://operator.example/terms", ContactEmail: "contact@operator.example",
		PublicClickHouse: publicCH{URL: "https://ch.example/", DB: "sla", User: "public"},
	}
}

// Every public link is required and checked; base URLs lose a trailing slash.
func TestCheckSiteConfig(t *testing.T) {
	c := validSiteConfig()
	if err := checkSiteConfig(&c); err != nil {
		t.Fatalf("valid config: %v", err)
	}
	for _, ok := range []string{"http://127.0.0.1:8090", "http://localhost:8090", "https://[::1]:8080"} {
		c := validSiteConfig()
		c.SiteURL = ok
		if err := checkSiteConfig(&c); err != nil {
			t.Errorf("site_url %q refused: %v", ok, err)
		}
	}
	if c.SiteURL != "https://status.example" || c.PublicClickHouse.URL != "https://ch.example" {
		t.Errorf("trailing slash kept: %q %q", c.SiteURL, c.PublicClickHouse.URL)
	}
	if h := c.SiteHost(); h != "status.example" {
		t.Errorf("SiteHost = %q", h)
	}
	bad := map[string]func(*Config){
		"no site_url":            func(c *Config) { c.SiteURL = "" },
		"site_url with path":     func(c *Config) { c.SiteURL = "https://status.example/x" },
		"site_url with query":    func(c *Config) { c.SiteURL = "https://status.example?x=1" },
		"site_url not http":      func(c *Config) { c.SiteURL = "ftp://status.example" },
		"site_url relative":      func(c *Config) { c.SiteURL = "status.example" },
		"site_url no hostname":   func(c *Config) { c.SiteURL = "https://:8080" },
		"public ch no hostname":  func(c *Config) { c.PublicClickHouse.URL = "https://:" },
		"terms_url no hostname":  func(c *Config) { c.TermsURL = "https://:443/terms" },
		"no public ch url":       func(c *Config) { c.PublicClickHouse.URL = "" },
		"public ch url path":     func(c *Config) { c.PublicClickHouse.URL = "https://ch.example/db" },
		"no public ch user":      func(c *Config) { c.PublicClickHouse.User = "" },
		"no operator_url":        func(c *Config) { c.OperatorURL = "" },
		"operator_url js":        func(c *Config) { c.OperatorURL = "javascript:alert(1)" },
		"operator_url with user": func(c *Config) { c.OperatorURL = "https://u:p@operator.example" },
		"no terms_url":           func(c *Config) { c.TermsURL = "" },
		"no contact_email":       func(c *Config) { c.ContactEmail = "" },
		"contact_email no at":    func(c *Config) { c.ContactEmail = "contact" },
		"contact_email named":    func(c *Config) { c.ContactEmail = "Ops <ops@operator.example>" },
	}
	for name, mod := range bad {
		c := validSiteConfig()
		mod(&c)
		if err := checkSiteConfig(&c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// JSON-LD placeholders are filled JSON-escaped, so a value cannot end the string
// or the <script> element.
func TestLDEscapes(t *testing.T) {
	c := Config{SiteURL: "https://status.example", OperatorURL: `https://op.example/"</script><x>`}
	got := string(c.ld(`[{"url":"{operator_url}","site":"{site_url}/sla","text":"on {site_host}"}]`))
	var v []map[string]string
	if err := json.Unmarshal([]byte(got), &v); err != nil {
		t.Fatalf("not JSON: %v: %s", err, got)
	}
	if v[0]["url"] != c.OperatorURL || v[0]["site"] != "https://status.example/sla" || v[0]["text"] != "on status.example" {
		t.Errorf("filled wrong: %v", v)
	}
	if strings.Contains(got, "<") || strings.Contains(got, "{") && strings.Contains(got, "_url}") {
		t.Errorf("unescaped or unfilled: %s", got)
	}
}

// No page names a hostname of its own: every link to the site, the operator and
// the public database comes from the config (the source repo link aside).
func TestPagesUseConfiguredHosts(t *testing.T) {
	s := chromeServer(t)
	builtIn := regexp.MustCompile(`flash(proxy)?\.(com|io)|ch\.flash`)
	for _, path := range []string{"/", "/datacenter", "/sla", "/incidents", "/weekly", "/monthly/2026-11", "/robots.txt", "/sitemap.xml", "/llms.txt"} {
		w := wkGet(s, path)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, w.Code)
		}
		body := strings.ReplaceAll(w.Body.String(), "github.com/flashproxy-web/flashproxy-sla", "")
		if m := builtIn.FindString(body); m != "" {
			t.Errorf("%s names built-in host %q", path, m)
		}
	}
	body := wkGet(s, "/sla").Body.String()
	for _, want := range []string{
		`<a href="https://operator.example/legal/terms">Terms of Service</a>`,
		`<a href="mailto:disputes@operator.example">disputes@operator.example</a>`,
		`<code>https://ch.status.example</code>`,
		`<code>public-user</code> · Password: <code>public-key</code> · Database: <code>sla</code>`,
		`curl https://ch.status.example/ -H 'X-ClickHouse-User: public-user' -H 'X-ClickHouse-Key: public-key' -d 'SELECT * FROM sla.probe_raw LIMIT 10'`,
		`<a href="/" class="plain">status.example</a>`,
		`<a href="/sla" class="plain">status.example/sla</a>`,
		`"url":"https://status.example/sla"`,
		`"url":"https://operator.example"`,
		`the ClickHouse metrics database that powers status.example`,
		`<li id="monthly_availability"><strong>Monthly Availability</strong>`, // target of the figures' footnote link
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/sla lacks %s", want)
		}
	}
	for path, want := range map[string]string{
		"/":          `"url":"https://status.example"},`,
		"/incidents": `"url":"https://status.example/incidents"`,
		"/weekly":    `"url":"https://status.example/weekly"`,
	} {
		if b := wkGet(s, path).Body.String(); !strings.Contains(b, want) {
			t.Errorf("%s JSON-LD lacks %s", path, want)
		}
	}
}
