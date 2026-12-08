package version

import "testing"

func TestNormalized(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"v1.2.3", "1.2.3"},
		{" 1.2.3 ", "1.2.3"},
		{"v1.2.3-beta", "1.2.3"},
		{"v1.2.3+build5", "1.2.3"},
		{"", "0.0.0"},
	}

	for _, tt := range tests {
		got := Normalized(tt.in)
		if got != tt.want {
			t.Fatalf("Normalized(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestCompare(t *testing.T) {
	tests := []struct {
		a    string
		b    string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"1.0.1", "1.0.0", 1},
		{"1.0.0", "1.0.1", -1},
		{"1.2.0", "1.10.0", -1},
		{"v1.2.3-beta", "1.2.3", -1},
		{"1.2.3+build5", "1.2.3", 0},
		{"2.6.6", "2.7.0-beta.1", -1},
		{"2.7.0-beta.1", "2.7.0-beta.2", -1},
		{"2.7.0-beta.2", "2.7.0-beta.10", -1},
		{"2.7.0-beta.1", "2.7.0-rc.1", -1},
		{"2.7.0-rc.1", "2.7.0", -1},
		{"2.7.0-dev.abc1234", "2.7.0", -1},
		{"2.7.0-dev.abc1234", "2.6.6", 1},
		{"2.7.0-dev.0012345", "2.7.0-dev.0012345", 0},
		{"2.7.0-beta", "2.7.0-beta.1", -1},
		{"2.7.0-1", "2.7.0-beta", -1},
		{"v2.7.0", "2.7.0", 0},
	}

	for _, tt := range tests {
		got := Compare(tt.a, tt.b)
		if got != tt.want {
			t.Fatalf("Compare(%q, %q) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestIsValid(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"dev", false},
		{"", false},
		{"   ", false},
		{"v2.2.1", true},
		{"2.2.1", true},
		{"2.2.1-beta", true},
		{"2.7.0-dev.abc1234", true},
		{"2.7.0-dev.0012345", true},
		{"2.7.0-beta.1", true},
		{"2.7.0-", false},
		{"2.7.0-beta..1", false},
		{"2.7.0-be ta", false},
		{"2.2.1+build5", true},
	}

	for _, tt := range tests {
		got := IsValid(tt.in)
		if got != tt.want {
			t.Fatalf("IsValid(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}
