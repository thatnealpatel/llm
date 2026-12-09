package security

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestReadSecret(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		mode    os.FileMode
		missing bool
		want    string
		wantErr error
	}{
		{
			name: "Valid",
			data: "  value\n",
			mode: 0o600,
			want: "value",
		},
		{
			name:    "Empty",
			data:    " \n",
			mode:    0o600,
			wantErr: ErrInvalidSecret,
		},
		{
			name:    "Missing",
			missing: true,
			wantErr: os.ErrNotExist,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "secret")
			if !test.missing {
				if err := os.WriteFile(path, []byte(test.data), test.mode); err != nil {
					t.Fatalf("write secret: %v", err)
				}
			}
			got, err := ReadSecret(path)
			if !errors.Is(err, test.wantErr) {
				t.Errorf("ReadSecret error = %v, want %v", err, test.wantErr)
			}
			if got != test.want {
				t.Errorf("ReadSecret = %q, want %q", got, test.want)
			}
		})
	}
}
