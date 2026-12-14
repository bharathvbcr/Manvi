package main

import (
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
)

func TestServeBedrockBatchEnvVarsAcceptedAndWired(t *testing.T) {
	t.Setenv("MANVI_BEDROCK_BATCH_BUCKET", "acme-pr-review-batch")
	t.Setenv("MANVI_BEDROCK_BATCH_ROLE_ARN", "arn:aws:iam::123456789012:role/BedrockBatchRole")
	t.Setenv("MANVI_BEDROCK_BATCH_REGION", "us-west-2")
	t.Setenv("MANVI_BEDROCK_BATCH_STATE_DIR", "/tmp/manvi-batch-state")

	if _, err := flags.NewHarnessRegistry(""); err != nil {
		t.Fatalf("NewHarnessRegistry refused MANVI_BEDROCK_BATCH_* env vars: %v", err)
	}

	cfg := servePRReviewBatchConfig()
	if cfg.Bucket != "acme-pr-review-batch" ||
		cfg.RoleARN != "arn:aws:iam::123456789012:role/BedrockBatchRole" ||
		cfg.Region != "us-west-2" ||
		cfg.StateDir != "/tmp/manvi-batch-state" {
		t.Fatalf("unexpected servePRReviewBatchConfig: %+v", cfg)
	}
}
