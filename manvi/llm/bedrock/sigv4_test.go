package bedrock

import "testing"

// The canonical URI AWS computes for a non-S3 request is the request's
// escaped path URI-encoded once more, with only unreserved characters and
// '/' left alone. Every versioned Bedrock model ID carries a ':' ("-v1:0"),
// which url.PathEscape leaves raw on the wire and AWS encodes to %3A; signing
// it raw produced "signature does not match" on every SigV4 request.
func TestDoubleEncodePathMatchesAWSCanonicalURI(t *testing.T) {
	cases := []struct {
		name, escaped, want string
	}{
		{
			// The exact canonical path AWS reported in its 403 for this model.
			name:    "colon in versioned model id",
			escaped: "/model/us.anthropic.claude-haiku-4-5-20251001-v1:0/converse-stream",
			want:    "/model/us.anthropic.claude-haiku-4-5-20251001-v1%3A0/converse-stream",
		},
		{
			name:    "already escaped segment is encoded again",
			escaped: "/model/arn:aws:bedrock:us-east-1:1:inference-profile%2Fus.x/invoke",
			want:    "/model/arn%3Aaws%3Abedrock%3Aus-east-1%3A1%3Ainference-profile%252Fus.x/invoke",
		},
		{
			name:    "unreserved characters and slashes are kept",
			escaped: "/model/Az09-_.~/converse",
			want:    "/model/Az09-_.~/converse",
		},
		{
			name:    "sub-delims and at sign are encoded",
			escaped: "/a@b+c=d$e&f",
			want:    "/a%40b%2Bc%3Dd%24e%26f",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := doubleEncodePath(tc.escaped); got != tc.want {
				t.Fatalf("doubleEncodePath(%q)\n got  %q\n want %q", tc.escaped, got, tc.want)
			}
		})
	}
}
