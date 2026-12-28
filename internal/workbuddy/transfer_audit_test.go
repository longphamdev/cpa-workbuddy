package workbuddy

import (
	"strings"
	"testing"
	"time"
)

func TestAuditTransferPreviewRejectsOutOfRangeExpiryAndWarnsNoRenewal(t *testing.T) {
	micro := `[{"access_token":"a","uid":"u","domain":"copilot.tencent.com","expiresAt":` +
		`1700000000000000}]`
	records, err := parseTransferFile([]byte(micro))
	if err != nil {
		t.Fatal(err)
	}
	if records[0].problem == "" || !strings.Contains(records[0].problem, "out of range") {
		t.Fatalf("microsecond expiry preview problem = %q, want out of range", records[0].problem)
	}
	preview, err := previewTransferFile([]byte(micro))
	if err != nil {
		t.Fatal(err)
	}
	if preview.Accounts[0].Importable || preview.Accounts[0].Problem == "" {
		t.Fatalf("out-of-range expiry preview = %+v", preview.Accounts[0])
	}

	noRenewal := `[{"access_token":"a","uid":"u","domain":"copilot.tencent.com"}]`
	preview, err = previewTransferFile([]byte(noRenewal))
	if err != nil {
		t.Fatal(err)
	}
	if !preview.Accounts[0].Importable || !strings.Contains(preview.Accounts[0].Warning, "no expiresAt or refresh_token") {
		t.Fatalf("bare record warning = %+v", preview.Accounts[0])
	}
}

func TestAuditTransferImportNamesUnreadableExistingFile(t *testing.T) {
	text := `[{"access_token":"new-access","refresh_token":"r","uid":"u","domain":"copilot.tencent.com","expiresAt":` +
		`1893456000000}]`
	call := func(method string, raw []byte) ([]byte, error) {
		switch method {
		case "host.auth.list":
			return []byte(`{"ok":true,"result":{"files":[{"id":"existing","auth_index":"idx-bad","name":"broken.json","provider":"workbuddy"}]}}`), nil
		case "host.auth.get":
			return []byte(`{"ok":true,"result":{"auth_index":"idx-bad","name":"broken.json","json":{"provider":"workbuddy","type":"workbuddy","uid":"broken"}}}`), nil
		default:
			t.Fatalf("unexpected host call %s", method)
			return nil, nil
		}
	}
	_, err := importTransferRecords(call, text, []int{0})
	if err == nil || !strings.Contains(err.Error(), "broken.json") {
		t.Fatalf("import error = %v, want unreadable filename", err)
	}
}

func TestAuditImportNewRefreshClearsExpiredRefreshExpiry(t *testing.T) {
	expired := time.Now().Add(-time.Hour).UTC()
	base := credential{
		Provider: provider, Type: provider, CredentialType: "browser", Version: credentialVersion,
		Site: "workbuddy", UID: "u", AccessToken: "old-access", RefreshToken: "old-refresh",
		Domain: "copilot.tencent.com", TokenType: "Bearer", RefreshExpiresAt: &expired,
	}
	target, _ := selectSite("workbuddy")
	next, err := credentialFromTransferRecord(transferRecord{
		AccessToken: "new-access", RefreshToken: "new-refresh", UID: "u", Domain: "copilot.tencent.com",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	}, target)
	if err != nil {
		t.Fatal(err)
	}
	merged := mergeImportedCredential(base, next)
	if merged.RefreshToken != "new-refresh" {
		t.Fatalf("refresh token = %q", merged.RefreshToken)
	}
	if merged.RefreshExpiresAt != nil {
		t.Fatalf("new refresh token kept old expiry %v", merged.RefreshExpiresAt)
	}
}
