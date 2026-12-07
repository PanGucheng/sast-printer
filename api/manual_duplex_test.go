package api

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"goprint/config"

	"github.com/go-pdf/fpdf"
	pdfapi "github.com/pdfcpu/pdfcpu/pkg/api"
	pdfmodel "github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
)

func TestBuildOrderedPDFWithForm(t *testing.T) {
	if _, err := exec.LookPath("pdftocairo"); err != nil {
		t.Skip("pdftocairo is required to test PDF form rendering")
	}

	dir := t.TempDir()
	cfg := testManualDuplexConfig()
	cfg.Printing.TempDir = dir
	prevCfg := getConfig()
	SetConfig(cfg)
	t.Cleanup(func() { SetConfig(prevCfg) })

	source := filepath.Join(dir, "form.pdf")
	formJSON := filepath.Join(dir, "form.json")
	const spec = `{
		"paper": "A4",
		"fonts": {
			"input": {"name": "Helvetica", "size": 12}
		},
		"pages": {
			"1": {
				"content": {
					"textfield": [{"id": "field1", "pos": [100, 700], "width": 120, "height": 20, "value": "hello", "font": {"name": "$input", "size": 12}}]
				}
			}
		}
	}`
	if err := os.WriteFile(formJSON, []byte(spec), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := pdfapi.CreateFile(context.Background(), "", formJSON, source, nil); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "print.pdf")
	if err := buildOrderedPDF(source, output, []string{"1", "1"}); err != nil {
		t.Fatal(err)
	}
	printPDF, err := pdfapi.ReadContextFile(context.Background(), output)
	if err != nil {
		t.Fatal(err)
	}
	if printPDF.PageCount != 2 || printPDF.Form != nil {
		t.Fatalf("printed PDF has %d pages, interactive form = %t", printPDF.PageCount, printPDF.Form != nil)
	}
}

func TestClaimManualDuplexPendingPreventsConcurrentUse(t *testing.T) {
	prevCfg := getConfig()
	SetConfig(testManualDuplexConfig())
	defer SetConfig(prevCfg)

	dir := t.TempDir()
	t.Setenv("GOPRINT_MANUAL_DUPLEX_STATE_DIR", dir)
	source := filepath.Join(dir, "input.pdf")
	if err := os.WriteFile(source, []byte("remaining pages"), 0o600); err != nil {
		t.Fatal(err)
	}
	token, _, err := saveManualDuplexPending("job-1", "printer-1", source, 1, "", 1)
	if err != nil {
		t.Fatalf("saveManualDuplexPending: %v", err)
	}
	defer deleteManualDuplexPending(token)

	item, err := readManualDuplexPending(filepath.Join(dir, token))
	if err != nil {
		t.Fatal(err)
	}
	if content, err := os.ReadFile(item.RemainingFilePath); err != nil || string(content) != "remaining pages" {
		t.Fatalf("remaining pages after reload = %q, %v", content, err)
	}

	if _, err := claimManualDuplexAction(token, false); err != nil {
		t.Fatal("first claimManualDuplexAction failed")
	}
	if _, err := claimManualDuplexAction(token, false); err == nil {
		t.Fatal("second claimManualDuplexAction succeeded while action was in progress")
	}

	releaseManualDuplexPending(token)
	if _, err := claimManualDuplexAction(token, false); err != nil {
		t.Fatal("claimManualDuplexAction failed after release")
	}
}

func TestManualDuplexTimeoutUsesPageCountAndMinimum(t *testing.T) {
	prevCfg := getConfig()
	SetConfig(testManualDuplexConfig())
	defer SetConfig(prevCfg)

	printer := config.PrinterConfig{ID: "printer-1", ManualDuplexPerPageTimeout: "45s"}
	if got, want := manualDuplexTimeout(printer, 3), 10*time.Minute; got != want {
		t.Fatalf("manualDuplexTimeout short job = %s, want %s", got, want)
	}
	if got, want := manualDuplexTimeout(printer, 20), 15*time.Minute; got != want {
		t.Fatalf("manualDuplexTimeout long job = %s, want %s", got, want)
	}
}

func TestExtendManualDuplexPendingRequiresExtendWindow(t *testing.T) {
	prevCfg := getConfig()
	SetConfig(testManualDuplexConfig())
	defer SetConfig(prevCfg)

	dir := t.TempDir()
	t.Setenv("GOPRINT_MANUAL_DUPLEX_STATE_DIR", dir)
	source := filepath.Join(dir, "input.pdf")
	if err := os.WriteFile(source, []byte("remaining pages"), 0o600); err != nil {
		t.Fatal(err)
	}
	token, _, err := saveManualDuplexPending("job-1", "printer-1", source, 1, "", 1)
	if err != nil {
		t.Fatalf("saveManualDuplexPending: %v", err)
	}
	defer deleteManualDuplexPending(token)

	pending, ok, err := extendManualDuplexPending(token)
	if !ok {
		t.Fatal("extendManualDuplexPending did not find hook")
	}
	if err == nil {
		t.Fatalf("extendManualDuplexPending succeeded too early; expires_at=%s", pending.ExpiresAt)
	}

	stateDir := filepath.Join(dir, token)
	item, err := readManualDuplexPending(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	item.ExpiresAt = time.Now().Add(2 * time.Minute)
	if err := writeManualDuplexPending(stateDir, item); err != nil {
		t.Fatal(err)
	}

	extended, ok, err := extendManualDuplexPending(token)
	if !ok || err != nil {
		t.Fatalf("extendManualDuplexPending near expiry ok=%t err=%v", ok, err)
	}

	remaining := time.Until(extended.ExpiresAt)
	if remaining < 9*time.Minute || remaining > 10*time.Minute {
		t.Fatalf("extended remaining = %s, want close to 10m", remaining)
	}
}

func testManualDuplexConfig() *config.Config {
	return &config.Config{
		Printing: config.PrintingConfig{
			ManualDuplexMinTimeout:   "10m",
			ManualDuplexExtendWindow: "3m",
		},
		Printers: []config.PrinterConfig{
			{
				ID:                         "printer-1",
				URI:                        "ipp://localhost:631/printers/printer-1",
				ManualDuplexPerPageTimeout: "30s",
			},
		},
	}
}

func TestBuildOrderedPDFPreservesRepeatedPageOrder(t *testing.T) {
	dir := t.TempDir()
	cfg := testManualDuplexConfig()
	cfg.Printing.TempDir = dir
	old := getConfig()
	SetConfig(cfg)
	t.Cleanup(func() { SetConfig(old) })

	source := filepath.Join(dir, "source.pdf")
	pdf := fpdf.New("P", "pt", "A4", "")
	for _, width := range []float64{300, 400} {
		pdf.AddPageFormat("P", fpdf.SizeType{Wd: width, Ht: 500})
	}
	if err := pdf.OutputFileAndClose(source); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "copies.pdf")
	want := []float64{400, 300, 400, 300}
	if err := buildOrderedPDF(source, output, []string{"2", "1", "2", "1"}); err != nil {
		t.Fatal(err)
	}
	dims, err := pdfapi.PageDimsFile(context.Background(), output)
	if err != nil || len(dims) != len(want) {
		t.Fatalf("pages=%v, err=%v", dims, err)
	}
	for i, width := range want {
		if dims[i].Width != width {
			t.Fatalf("page %d width=%.0f want=%.0f", i+1, dims[i].Width, width)
		}
	}
}

func TestCountPDFPagesAcceptsAES128BitLengthInCryptFilter(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "plain.pdf")
	pdf := fpdf.New("P", "pt", "A4", "")
	pdf.AddPage()
	pdf.AddPage()
	if err := pdf.OutputFileAndClose(plain); err != nil {
		t.Fatal(err)
	}

	encrypted := filepath.Join(dir, "encrypted.pdf")
	encConf := pdfmodel.NewAESConfiguration("", "owner-secret", 128)
	if err := pdfapi.EncryptFile(context.Background(), plain, encrypted, encConf); err != nil {
		t.Fatal(err)
	}

	// Rewrite /CF/StdCF /Length from 16 (bytes) to 128 (bits), matching legacy producers such as iText 2.1.5.
	data, err := os.ReadFile(encrypted)
	if err != nil {
		t.Fatal(err)
	}
	idx := bytes.Index(data, []byte("/AESV2"))
	if idx < 0 {
		t.Fatal("encrypted fixture did not contain /AESV2")
	}
	rel := bytes.Index(data[idx:], []byte("/Length 16"))
	if rel < 0 {
		t.Fatalf("could not locate /Length 16 after /AESV2 in fixture")
	}
	pos := idx + rel
	// Replace "/Length 16" with "/Length 128" (keep byte offsets intact by trimming one trailing whitespace if present, or use xref-tolerant reader).
	replaced := append([]byte{}, data[:pos]...)
	replaced = append(replaced, []byte("/Length 128")...)
	replaced = append(replaced, data[pos+len("/Length 16"):]...)
	legacy := filepath.Join(dir, "legacy-aes128.pdf")
	if err := os.WriteFile(legacy, replaced, 0o600); err != nil {
		t.Fatal(err)
	}

	pages, err := countPDFPages(legacy)
	if err != nil {
		t.Fatalf("countPDFPages(legacy AESV2 Length=128) failed: %v", err)
	}
	if pages != 2 {
		t.Fatalf("countPDFPages = %d, want 2", pages)
	}
}
