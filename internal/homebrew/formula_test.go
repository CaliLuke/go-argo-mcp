package homebrew

import (
	"strings"
	"testing"
)

func TestRenderFormula(t *testing.T) {
	checksums := completeChecksums()
	formula, err := Render("1.2.3", checksums)
	if err != nil {
		t.Fatalf("Render returned error: %v", err)
	}
	text := strings.Join(strings.Fields(string(formula)), " ")
	for archive, sum := range checksums {
		pair := `releases/download/v1.2.3/` + archive + `" sha256 "` + sum + `"`
		if !strings.Contains(text, pair) {
			t.Errorf("missing archive or mismatched checksum for %s", archive)
		}
	}
	for _, expected := range []string{
		`version "1.2.3"`,
		`system bin/"go-argo-mcp", "--version"`,
	} {
		if !strings.Contains(text, expected) {
			t.Errorf("formula does not contain %q", expected)
		}
	}
}

func TestRenderCaskUsesDarwinArchivesForBothArchitectures(t *testing.T) {
	cask, err := RenderCask("1.2.3", map[string]string{
		darwinARM64: strings.Repeat("a", 64),
		darwinAMD64: strings.Repeat("b", 64),
	})
	if err != nil {
		t.Fatalf("RenderCask returned error: %v", err)
	}
	for _, expected := range []string{
		`cask "go-argo-mcp" do`,
		`arch arm: "arm64", intel: "x86_64"`,
		`version "1.2.3"`,
		`sha256 arm:   "` + strings.Repeat("a", 64) + `",`,
		`intel: "` + strings.Repeat("b", 64) + `"`,
		`releases/download/v#{version}/go-argo-mcp_Darwin_#{arch}.tar.gz`,
		`binary "go-argo-mcp"`,
	} {
		if !strings.Contains(string(cask), expected) {
			t.Errorf("cask does not contain %q", expected)
		}
	}
}

func TestRenderRejectsInvalidInput(t *testing.T) {
	for name, renderPackage := range map[string]func(string, map[string]string) ([]byte, error){"formula": Render, "cask": RenderCask} {
		t.Run(name, func(t *testing.T) {
			sums := completeChecksums()
			if _, err := renderPackage("v1.2.3", sums); err == nil {
				t.Fatal("accepted version with v prefix")
			}
			delete(sums, darwinARM64)
			if _, err := renderPackage("1.2.3", sums); err == nil {
				t.Fatal("accepted missing checksum")
			}
			sums[darwinARM64] = strings.Repeat("x", 64)
			if _, err := renderPackage("1.2.3", sums); err == nil {
				t.Fatal("accepted invalid checksum")
			}
		})
	}
}

func TestParseChecksumsRejectsAmbiguousInput(t *testing.T) {
	line := strings.Repeat("a", 64) + "  " + darwinARM64 + "\n"
	for _, input := range []string{"not-a-checksum  file", line + line} {
		if _, err := ParseChecksums(strings.NewReader(input)); err == nil {
			t.Errorf("accepted invalid checksum input %q", input)
		}
	}
}

func completeChecksums() map[string]string {
	return map[string]string{
		darwinARM64: strings.Repeat("a", 64),
		darwinAMD64: strings.Repeat("b", 64),
		linuxARM64:  strings.Repeat("c", 64),
		linuxAMD64:  strings.Repeat("d", 64),
	}
}
