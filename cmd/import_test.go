package cmd

import "testing"

func TestSignalDesktopImporterFromArgs(t *testing.T) {
	tests := []struct {
		name           string
		args           []string
		wantSupportDir string
		wantMyName     string
		wantMyAddress  string
		wantSinceMS    int64
	}{
		{
			name:        "default profile leaves SinceMS at platform default unless --full",
			args:        nil,
			wantMyName:  "Me",
			wantSinceMS: 0,
		},
		{
			name:        "default profile with --full runs full import",
			args:        []string{"--full"},
			wantMyName:  "Me",
			wantSinceMS: -1,
		},
		{
			name:           "explicit support dir runs full import without --full",
			args:           []string{"/tmp/older-signal-profile", "--name", "Max", "--account=+15551230000"},
			wantSupportDir: "/tmp/older-signal-profile",
			wantMyName:     "Max",
			wantMyAddress:  "+15551230000",
			wantSinceMS:    -1,
		},
		{
			name:           "whitespace-only support dir leaves SinceMS at platform default",
			args:           []string{"   "},
			wantSupportDir: "   ",
			wantMyName:     "Me",
			wantSinceMS:    0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := signalDesktopImporterFromArgs(tt.args)
			if got.SupportDir != tt.wantSupportDir {
				t.Errorf("SupportDir = %q, want %q", got.SupportDir, tt.wantSupportDir)
			}
			if got.MyName != tt.wantMyName {
				t.Errorf("MyName = %q, want %q", got.MyName, tt.wantMyName)
			}
			if got.MyAddress != tt.wantMyAddress {
				t.Errorf("MyAddress = %q, want %q", got.MyAddress, tt.wantMyAddress)
			}
			if got.SinceMS != tt.wantSinceMS {
				t.Errorf("SinceMS = %d, want %d", got.SinceMS, tt.wantSinceMS)
			}
		})
	}
}
