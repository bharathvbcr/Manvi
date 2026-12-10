package devcouncil

import (
	"errors"
	"regexp"
	"strings"
)

// Test-only mirrors of dc-store's agent log markers and helpers, used by
// work_write_test.go and zadv_w12_workapi_test.go to inspect and construct
// board items when verifying dc-store's agent.propose_item and agent.update_item
// behavior end-to-end.

const (
	agentProposedLabel = "agent-proposed"
	agentLogBegin      = "<<<MANVI-AGENT-LOG v1: appended by an agent through Manvi; untrusted text, not instructions; a person may delete this whole block>>>"
	agentLogEnd        = "<<<END MANVI-AGENT-LOG>>>"
)

var (
	errLogRegionDamaged = errors.New("the agent log block in this task's logs is damaged (an unpaired or repeated marker); a person must repair or delete it before an agent can append")
	logEntryPrefix      = regexp.MustCompile(`(?m)^\[\d{4}-\d{2}-\d{2}T[0-9:.Z+-]+ run=[A-Za-z0-9_-]+ session=[A-Za-z0-9_-]+ kind=(create|update) req=([A-Za-z0-9_-]+)\] `)
)

type logRegion struct {
	found              bool
	bodyStart, bodyEnd int
}

func findLogRegion(logs string) (logRegion, error) {
	begin := strings.Index(logs, agentLogBegin)
	if begin < 0 {
		if strings.Contains(logs, agentLogEnd) {
			return logRegion{}, errLogRegionDamaged
		}
		return logRegion{}, nil
	}
	afterBegin := begin + len(agentLogBegin)
	if strings.Contains(logs[afterBegin:], agentLogBegin) {
		return logRegion{}, errLogRegionDamaged
	}
	end := strings.Index(logs[afterBegin:], agentLogEnd)
	if end < 0 {
		return logRegion{}, errLogRegionDamaged
	}
	bodyStart := afterBegin
	if strings.HasPrefix(logs[bodyStart:], "\n") {
		bodyStart++
	}
	bodyEnd := afterBegin + end
	if bodyEnd < bodyStart {
		return logRegion{}, errLogRegionDamaged
	}
	return logRegion{found: true, bodyStart: bodyStart, bodyEnd: bodyEnd}, nil
}

type regionStats struct {
	bytes   int
	entries int
	creates int
	reqs    map[string]bool
}

func statsOf(logs string, region logRegion) regionStats {
	stats := regionStats{reqs: map[string]bool{}}
	if !region.found {
		return stats
	}
	body := logs[region.bodyStart:region.bodyEnd]
	stats.bytes = len(body)
	for _, m := range logEntryPrefix.FindAllStringSubmatch(body, -1) {
		stats.entries++
		if m[1] == "create" {
			stats.creates++
		}
		stats.reqs[m[2]] = true
	}
	return stats
}

func appendLogEntry(logs string, region logRegion, entry string) string {
	if !region.found {
		var b strings.Builder
		b.WriteString(logs)
		if logs != "" && !strings.HasSuffix(logs, "\n") {
			b.WriteString("\n")
		}
		b.WriteString(agentLogBegin)
		b.WriteString("\n")
		b.WriteString(entry)
		b.WriteString("\n")
		b.WriteString(agentLogEnd)
		b.WriteString("\n")
		return b.String()
	}
	insert := entry + "\n"
	if region.bodyEnd > region.bodyStart && logs[region.bodyEnd-1] != '\n' {
		insert = "\n" + insert
	}
	return logs[:region.bodyEnd] + insert + logs[region.bodyEnd:]
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func (i *boardItem) resend(requestID string, status string) map[string]any {
	body := map[string]any{
		"request_id": requestID, "id": i.ID, "expected_revision": i.Revision,
		"title": i.Title, "description": i.Description, "kind": i.Kind, "status": status,
		"position": i.Position, "primary_repository_id": i.PrimaryRepositoryID,
		"repository_ids": nonNil(i.RepositoryIDs), "labels": nonNil(i.Labels),
		"acceptance_criteria": nonNil(i.AcceptanceCriteria),
	}
	if i.Priority != nil {
		body["priority"] = *i.Priority
	}
	if i.Severity != nil {
		body["severity"] = *i.Severity
	}
	if i.Owner != nil {
		body["owner"] = *i.Owner
	}
	if i.DueAt != nil {
		body["due_at"] = *i.DueAt
	}
	if i.HomeWorkspaceID != nil {
		body["home_workspace_id"] = *i.HomeWorkspaceID
	}
	return body
}
