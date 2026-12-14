package engine

import "testing"

func TestCompressedInPipelineCoversEveryCodec(t *testing.T) {
	cases := []struct {
		codec string
		want  bool
	}{
		{"mysql-sql", true},
		{"mariadb-sql", true},
		{"mysql-native", true},
		{"mariadb-native", true},
		{MySQLPhysicalFormat, true},
		{"pg-custom", false},
		{"mongo-archive", false},
		{"pg-base", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := CompressedInPipeline(tc.codec); got != tc.want {
			t.Errorf("CompressedInPipeline(%q) = %v, want %v", tc.codec, got, tc.want)
		}
	}
}
