package newapi

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/mail"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type SMTPMapping struct {
	BundleSHA256              string `json:"bundle_sha256"`
	ExpectedCurrentSMTPSHA256 string `json:"expected_current_smtp_sha256"`
	// This is an explicit protocol disposition, not evidence of delivery or
	// a claim that an uncontacted provider supports the native AUTH mechanism.
	AuthenticationPolicy string `json:"authentication_policy"`
}

type SMTPPlan struct {
	BundleSHA256         string    `json:"bundle_sha256"`
	Configured           bool      `json:"source_smtp_configured"`
	Disposition          string    `json:"disposition"`
	SourceTransport      string    `json:"source_transport"`
	NativeTLSRequired    bool      `json:"native_tls_required"`
	AuthenticationPolicy string    `json:"authentication_policy"`
	Differences          []string  `json:"native_differences"`
	Findings             []Finding `json:"requires_resolution"`
	Ready                bool      `json:"ready_for_native_smtp_import"`
	// Includes host, account, sender and password. Only the native settings
	// owner receives them; reports/errors never serialize these values.
	Native service.SMTPConfig `json:"-"`
}

func PlanSMTP(b Bundle, m SMTPMapping) (*SMTPPlan, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	hash, err := b.Fingerprint()
	if err != nil {
		return nil, err
	}
	if hash != m.BundleSHA256 {
		return nil, errors.New("SMTP mapping must name the exact source bundle fingerprint")
	}
	p := &SMTPPlan{BundleSHA256: hash, AuthenticationPolicy: m.AuthenticationPolicy, Differences: []string{}, Findings: []Finding{}}
	baseline, err := hex.DecodeString(m.ExpectedCurrentSMTPSHA256)
	if err != nil || len(baseline) != sha256.Size {
		p.Findings = append(p.Findings, Finding{Code: "NATIVE_SMTP_BASELINE_REQUIRED", Detail: "prepare a mapping against the actual native SMTP settings before replacing them"})
	}
	rows, err := decodeRows[struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}](b, "options")
	if err != nil {
		return nil, err
	}
	o := map[string]string{}
	for _, row := range rows {
		if !strings.HasPrefix(row.Key, "SMTP") && row.Key != "SystemName" {
			continue
		}
		if _, exists := o[row.Key]; exists {
			return nil, errors.New("duplicate source SMTP option; refusing ambiguous effective configuration")
		}
		o[row.Key] = row.Value
	}
	p.Configured = o["SMTPServer"] != "" || o["SMTPAccount"] != ""
	if !p.Configured {
		p.Disposition = "source-unconfigured-preserve-inactive-native-settings"
		p.SourceTransport = "none"
		if m.AuthenticationPolicy != "" {
			p.Findings = append(p.Findings, Finding{Code: "SMTP_AUTH_POLICY_NOT_APPLICABLE", Detail: "an unconfigured source has no SMTP authentication policy to migrate"})
		}
		p.Ready = len(p.Findings) == 0
		return p, nil
	}
	p.Disposition = "native-settings-and-email-service"
	p.Native = service.SMTPConfig{Host: o["SMTPServer"], Port: 587, Username: o["SMTPAccount"], Password: o["SMTPToken"], From: o["SMTPFrom"], FromName: "New API"}
	if value, exists := o["SMTPPort"]; exists {
		p.Native.Port, err = strconv.Atoi(value)
		if err != nil || p.Native.Port < 1 || p.Native.Port > 65535 {
			p.Findings = append(p.Findings, Finding{Code: "SOURCE_SMTP_PORT_INVALID", Detail: "source SMTP port is not representable as a valid native TCP port"})
		}
	}
	if p.Native.From == "" {
		p.Native.From = p.Native.Username // common.SendEmail's effective fallback
	}
	if value, exists := o["SystemName"]; exists {
		p.Native.FromName = value // backend mail display name has no browser fallback
	}
	for _, field := range []struct{ name, value string }{
		{"SMTPServer", p.Native.Host}, {"SMTPAccount", p.Native.Username}, {"SMTPToken", p.Native.Password}, {"SMTPFrom", p.Native.From}, {"SystemName", p.Native.FromName},
	} {
		if strings.TrimSpace(field.value) != field.value {
			p.Findings = append(p.Findings, Finding{Code: "SMTP_NATIVE_READER_WOULD_CHANGE_VALUE", Detail: field.name + " cannot be preserved by the native trimmed SMTP reader; no automatic credential rewriting"})
		}
	}
	if p.Native.Host == "" || strings.ContainsAny(p.Native.Host, " /\\\t\r\n") || strings.Contains(p.Native.Host, ":") {
		p.Findings = append(p.Findings, Finding{Code: "SOURCE_SMTP_HOST_INVALID", Detail: "source SMTP host is empty or not a native host without a URL/embedded port"})
	}
	from, err := mail.ParseAddress(p.Native.From)
	if err != nil || from.Address != p.Native.From {
		p.Findings = append(p.Findings, Finding{Code: "SOURCE_SMTP_FROM_REQUIRED", Detail: "source effective sender must be a mailbox accepted unchanged by the native mail owner"})
	}
	if p.Native.Username == "" || p.Native.Password == "" {
		p.Findings = append(p.Findings, Finding{Code: "SMTP_ANONYMOUS_AUTH_UNSUPPORTED", Detail: "native EmailService always authenticates; source anonymous/partial credentials cannot silently become a different service"})
	}
	if o["SMTPInsecureSkipVerify"] == "true" {
		p.Findings = append(p.Findings, Finding{Code: "SMTP_INSECURE_TLS_UNSUPPORTED", Detail: "native SMTP verifies certificates; no insecure TLS bypass is introduced by migration"})
	}
	// Match the current source preference, not a guessed provider capability.
	prefersLogin := o["SMTPForceAuthLogin"] == "true" || strings.Contains(p.Native.Username, "outlook") || strings.Contains(p.Native.Username, "onmicrosoft") || p.Native.Host == "smtp.sendcloud.net" || p.Native.Host == "smtp.azurecomm.net"
	if prefersLogin {
		p.Findings = append(p.Findings, Finding{Code: "SOURCE_SMTP_LOGIN_PREFERENCE_UNSUPPORTED", Detail: "source prefers or forces AUTH LOGIN; the native PLAIN-only sender cannot be declared equivalent without an explicit native capability change"})
	}
	if m.AuthenticationPolicy != "native-plain" {
		p.Findings = append(p.Findings, Finding{Code: "SMTP_AUTH_POLICY_REQUIRED", Detail: "explicit native-plain disposition required: source auto AUTH can fall back to LOGIN/NTLM, while native EmailService uses PLAIN only"})
	}
	p.Differences = append(p.Differences, "native AUTH PLAIN only; explicit mapping is a protocol decision, NOT provider authentication/delivery evidence")
	implicitTLS := o["SMTPSSLEnabled"] == "true" || (p.Native.Port == 465 && o["SMTPStartTLSEnabled"] != "true")
	switch {
	case implicitTLS:
		p.SourceTransport = "implicit-tls"
	case o["SMTPStartTLSEnabled"] == "true":
		p.SourceTransport = "mandatory-starttls"
	default:
		p.SourceTransport = "no-starttls-upgrade"
	}
	p.Native.UseTLS = implicitTLS || o["SMTPStartTLSEnabled"] == "true"
	p.NativeTLSRequired = p.Native.UseTLS
	if p.Native.UseTLS {
		p.Differences = append(p.Differences, "native requires encrypted SMTP, trying implicit TLS then mandatory STARTTLS for a plaintext SMTP greeting")
	} else {
		p.Differences = append(p.Differences, "native opportunistically upgrades STARTTLS; source without TLS flags does not upgrade")
	}
	p.Ready = len(p.Findings) == 0
	return p, nil
}

func smtpValues(p *SMTPPlan) map[string]string {
	return map[string]string{
		service.SettingKeySMTPHost: p.Native.Host, service.SettingKeySMTPPort: strconv.Itoa(p.Native.Port),
		service.SettingKeySMTPUsername: p.Native.Username, service.SettingKeySMTPPassword: p.Native.Password,
		service.SettingKeySMTPFrom: p.Native.From, service.SettingKeySMTPFromName: p.Native.FromName,
		service.SettingKeySMTPUseTLS: strconv.FormatBool(p.Native.UseTLS),
	}
}

func smtpSettingKeys() []string {
	return []string{service.SettingKeySMTPHost, service.SettingKeySMTPPort, service.SettingKeySMTPUsername, service.SettingKeySMTPPassword, service.SettingKeySMTPFrom, service.SettingKeySMTPFromName, service.SettingKeySMTPUseTLS}
}
