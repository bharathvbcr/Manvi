package clidocs

import (
	"fmt"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
)

// Section marker IDs embedded in docs/CLI_AND_CONFIGURATION.md.
const (
	SectionCLICommandReference = "cli-command-reference"
	SectionHeadlessExitCodes   = "headless-exit-codes"
	SectionFlagCatalog         = "flag-catalog"
	SectionUserConfigAllowlist = "user-config-allowlist"
	SectionRepoAutoPreparation = "repo-auto-preparation"
)

// RenderCLIAndConfigDoc renders all five generated sections into existing
// docs/CLI_AND_CONFIGURATION.md content and returns the updated document.
func RenderCLIAndConfigDoc(existing string) (string, error) {
	flagTable, err := renderFlagCatalogTable()
	if err != nil {
		return "", err
	}

	sections := []struct {
		id   string
		body string
	}{
		{SectionCLICommandReference, renderCLICommandReference()},
		{SectionHeadlessExitCodes, renderHeadlessExitCodes()},
		{SectionFlagCatalog, flagTable},
		{SectionUserConfigAllowlist, renderUserConfigAllowlist()},
		{SectionRepoAutoPreparation, renderRepoAutoPreparation()},
	}

	out := existing
	for _, s := range sections {
		updated, err := replaceMarkedSection(out, s.id, s.body)
		if err != nil {
			return "", err
		}
		out = updated
	}
	return out, nil
}

func renderCLICommandReference() string {
	var b strings.Builder
	b.WriteString("| Command | Syntax / Options | Description |\n")
	b.WriteString("|---|---|---|\n")
	for _, cmd := range commands() {
		for _, row := range cmd.DocRows {
			fmt.Fprintf(&b, "| **%s** | %s | %s |\n",
				row.Title,
				row.Syntax,
				row.Description,
			)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func renderHeadlessExitCodes() string {
	var b strings.Builder
	b.WriteString("| Exit Code | Meaning | Interpretation |\n")
	b.WriteString("|---|---|---|\n")
	for _, ec := range headlessExitCodes {
		fmt.Fprintf(&b, "| `%d` | **%s** | %s |\n",
			ec.Code,
			ec.Meaning,
			ec.Interpretation,
		)
	}
	return strings.TrimRight(b.String(), "\n")
}

func renderFlagCatalogTable() (string, error) {
	reg, err := FullFlagRegistry()
	if err != nil {
		return "", fmt.Errorf("build flag registry: %w", err)
	}

	var b strings.Builder
	b.WriteString("| Flag Key | Environment Variable | Default | Safety Critical | Mutability | Description |\n")
	b.WriteString("|---|---|---|---|---|---|\n")
	for _, key := range reg.Keys() {
		def, ok := reg.Def(key)
		if !ok {
			continue
		}
		safety := "No"
		if def.Safety {
			safety = "**Yes**"
		}
		defVal := def.Default
		if defVal == "" {
			defVal = `""`
		}
		desc := escapeTableCell(def.Description)
		fmt.Fprintf(&b, "| `%s` | `%s` | `%s` | %s | `%s` | %s |\n",
			def.Key,
			flags.EnvKey(def.Key),
			escapeTableCell(defVal),
			safety,
			def.Mutable,
			desc,
		)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func renderUserConfigAllowlist() string {
	var b strings.Builder
	b.WriteString("| Allowed Key(s) | Scope | Purpose |\n")
	b.WriteString("|---|---|---|\n")
	for _, entry := range UserConfigAllowlist() {
		fmt.Fprintf(&b, "| %s | %s | %s |\n",
			entry.KeyPattern,
			entry.Scope,
			entry.Purpose,
		)
	}
	return strings.TrimRight(b.String(), "\n")
}

func renderRepoAutoPreparation() string {
	var prepares []string
	var readOnly []string

	prepares = append(prepares, "the bare `manvi` face")
	for _, c := range commands() {
		label := formatCommandLabel(c)
		switch c.Prepare {
		case PrepareAlways, PrepareWithArg:
			prepares = append(prepares, label)
		case PrepareSubcommands:
			prepares = append(prepares, fmt.Sprintf("`%s %s`", c.Name, strings.Join(c.PrepareSubcommands, "|")))
			for _, ro := range c.ReadOnlySubcommands {
				readOnly = append(readOnly, fmt.Sprintf("`%s %s`", c.Name, ro))
			}
		case PrepareNever:
			readOnly = append(readOnly, label)
		}
	}
	readOnly = append(readOnly, "`<command> --help`", "an unknown command", "a missing or unknown subcommand")

	var b strings.Builder
	fmt.Fprintf(&b, "Commands that keep state prepare the repository in which they run, so there is no separate init step: %s.\n\n",
		joinEnglishList(prepares))
	fmt.Fprintf(&b, "Every other command leaves the working tree exactly as it found it: %s. An agent can probe a checkout with any of them without dirtying it.",
		joinEnglishList(readOnly))
	return b.String()
}

func formatCommandLabel(c CommandSpec) string {
	if c.Name == "use" {
		return "`use`/`global`"
	}
	return "`" + c.Name + "`"
}

func joinEnglishList(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " and " + items[1]
	default:
		return strings.Join(items[:len(items)-1], ", ") + ", and " + items[len(items)-1]
	}
}

func escapeTableCell(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "|", `\|`)
	return strings.TrimSpace(s)
}

func replaceMarkedSection(doc, id, body string) (string, error) {
	begin := fmt.Sprintf("<!-- BEGIN GENERATED: %s -->", id)
	end := fmt.Sprintf("<!-- END GENERATED: %s -->", id)

	startIdx := strings.Index(doc, begin)
	if startIdx < 0 {
		return "", fmt.Errorf("missing marker %q", begin)
	}
	afterBegin := startIdx + len(begin)
	endRel := strings.Index(doc[afterBegin:], end)
	if endRel < 0 {
		return "", fmt.Errorf("missing marker %q", end)
	}
	endIdx := afterBegin + endRel

	return doc[:afterBegin] + "\n" + body + "\n" + doc[endIdx:], nil
}
