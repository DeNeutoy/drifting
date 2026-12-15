package syncer

import "testing"

func TestParseS3URI(t *testing.T) {
	tests := []struct {
		raw    string
		bucket string
		key    string
		ok     bool
	}{
		{"s3://my-bucket/sessions/t1/r1/trace.db", "my-bucket", "sessions/t1/r1/trace.db", true},
		{"s3://my-bucket/sessions/t1/r1/", "my-bucket", "sessions/t1/r1/", true},
		{"s3://my-bucket/", "", "", false},
		{"s3://my-bucket", "", "", false},
		{"/local/path/trace.db", "", "", false},
		{"20261215-052417-17c22b", "", "", false},
	}

	for _, tc := range tests {
		b, k, ok := ParseS3URI(tc.raw)
		if ok != tc.ok || b != tc.bucket || k != tc.key {
			t.Errorf("ParseS3URI(%q) = (%q, %q, %v), want (%q, %q, %v)", tc.raw, b, k, ok, tc.bucket, tc.key, tc.ok)
		}
	}
}

func TestResolveS3Targets(t *testing.T) {
	tests := []struct {
		key       string
		wantFinal string
		wantLive  string
	}{
		{
			key:       "sessions/fix-auth/r1/trace.db",
			wantFinal: "sessions/fix-auth/r1/trace.db",
			wantLive:  "sessions/fix-auth/r1/live/trace.db",
		},
		{
			key:       "sessions/fix-auth/r1/live/trace.db",
			wantFinal: "",
			wantLive:  "sessions/fix-auth/r1/live/trace.db",
		},
		{
			key:       "sessions/fix-auth/r1/",
			wantFinal: "sessions/fix-auth/r1/trace.db",
			wantLive:  "sessions/fix-auth/r1/live/trace.db",
		},
		{
			key:       "custom/my_snapshot.db",
			wantFinal: "custom/my_snapshot.db",
			wantLive:  "",
		},
	}

	for _, tc := range tests {
		gotFinal, gotLive := ResolveS3Targets(tc.key)
		if gotFinal != tc.wantFinal || gotLive != tc.wantLive {
			t.Errorf("ResolveS3Targets(%q) = (%q, %q), want (%q, %q)", tc.key, gotFinal, gotLive, tc.wantFinal, tc.wantLive)
		}
	}
}

func TestNormalizeBucketAndPrefix(t *testing.T) {
	tests := []struct {
		rawBucket, explicitPrefix string
		wantBucket, wantPrefix    string
	}{
		{"drifting-test", "", "drifting-test", ""},
		{"drifting-test", "sessions", "drifting-test", "sessions"},
		{"s3://drifting-test", "", "drifting-test", ""},
		{"s3://drifting-test/", "", "drifting-test", ""},
		{"s3://drifting-test/sessions/", "", "drifting-test", "sessions"},
		{"s3://drifting-test/team/evals/", "", "drifting-test", "team/evals"},
		{"s3://drifting-test/sessions/", "override", "drifting-test", "override"},
	}

	for _, tc := range tests {
		gb, gp := NormalizeBucketAndPrefix(tc.rawBucket, tc.explicitPrefix)
		if gb != tc.wantBucket || gp != tc.wantPrefix {
			t.Errorf("NormalizeBucketAndPrefix(%q, %q) = (%q, %q), want (%q, %q)",
				tc.rawBucket, tc.explicitPrefix, gb, gp, tc.wantBucket, tc.wantPrefix)
		}
	}
}
