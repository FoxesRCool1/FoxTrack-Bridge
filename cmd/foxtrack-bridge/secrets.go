package main

import (
	"net/url"
	"strings"

	"foxtrack-bridge/config"
)

// allSecrets lists every stored secret in cfg: keys, tokens, passwords, access
// codes, URL logins and URLs that are themselves the credential. It is the one
// list behind the assistant's log redaction (logSecrets) and the check that a
// settings backup holds none of them (handleConfigExport). A new secret field in
// config must be added here; TestAllSecretsCoverConfig fails until it is.
//
// Values under 6 characters are left out: they would blank ordinary words in a
// log line, and nothing that short is a key.
func allSecrets(cfg *config.Config) []string { return collectSecrets(cfg, true) }

// exportSecrets is allSecrets without the identifiers: the Bambu account email
// and MQTT user name, and the user names in URL logins. A backup keeps some of
// those on purpose (a plug user name, an email channel's address can be the
// same text), so only values exportableConfig blanks may fail the backup check.
func exportSecrets(cfg *config.Config) []string { return collectSecrets(cfg, false) }

func collectSecrets(cfg *config.Config, identifiers bool) []string {
	if cfg == nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if len(s) >= 6 && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	addID := func(s string) {
		if identifiers {
			add(s)
		}
	}
	// addLogin adds the user and password of a user:pass@host address.
	addLogin := func(raw string) {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || u.User == nil {
			return
		}
		addID(u.User.Username())
		if pw, ok := u.User.Password(); ok {
			add(pw)
		}
	}

	add(cfg.APIKey)
	add(cfg.FoxTrack2APIKey)
	for i := range cfg.Printers {
		p := &cfg.Printers[i]
		add(p.LANCode)
		add(p.APIKey)
		add(p.HomeAssistantToken)
		for _, u := range printerURLs(p) {
			addLogin(*u)
		}
		if g := p.Plug; g != nil {
			add(g.LocalKey)
			add(g.Password)
			add(g.Token)
			addLogin(g.Address)
		}
	}
	if bc := cfg.BambuCloud; bc != nil {
		add(bc.AccessToken)
		addID(bc.Email)
		addID(bc.MQTTUsername)
	}
	if a := cfg.AI; a != nil {
		add(a.APIKey)
		addLogin(a.BaseURL)
	}
	if v := cfg.VirtualPrinter; v != nil {
		add(v.APIKey)
	}
	if n := cfg.Notifications; n != nil {
		for _, ch := range n.Channels {
			add(ch.Token)
			if notifyURLIsSecret(ch.Kind) {
				add(ch.URL)
			}
			addLogin(ch.URL)
			if ch.SMTP != nil {
				add(ch.SMTP.Password)
			}
		}
	}
	if m := cfg.MQTTExport; m != nil {
		add(m.Password)
	}
	if s := cfg.Spoolman; s != nil {
		addLogin(s.URL)
	}
	return out
}
