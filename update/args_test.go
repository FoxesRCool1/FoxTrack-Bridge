package update

import (
	"os"
	"reflect"
	"testing"
)

func TestWindowsArg(t *testing.T) {
	for in, want := range map[string]string{
		``:               `""`,
		`plain`:          `"plain"`,
		`C:\Bridge Two`:  `"C:\Bridge Two"`,
		`C:\Bridge Two\`: `"C:\Bridge Two\\"`,
		`say "hi"`:       `"say \"hi\""`,
		`a\"b`:           `"a\\\"b"`,
		`100%`:           `"100%"`,
		`tab	and space`:  `"tab	and space"`,
	} {
		if got := windowsArg(in); got != want {
			t.Errorf("windowsArg(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestBatchArgsDoublesPercent(t *testing.T) {
	got := batchArgs([]string{"--data-dir", `D:\%USERPROFILE%\b`})
	want := `"--data-dir" "D:\%%USERPROFILE%%\b"`
	if got != want {
		t.Fatalf("batchArgs = %s, want %s", got, want)
	}
	if batchArgs(nil) != "" {
		t.Fatal("no args must give an empty string")
	}
}

func TestShellArgs(t *testing.T) {
	got := shellArgs([]string{"--data-dir", "/Users/me/it's here", "--port=8081"})
	want := `'--data-dir' '/Users/me/it'\''s here' '--port=8081'`
	if got != want {
		t.Fatalf("shellArgs = %s, want %s", got, want)
	}
	if openArgs(nil) != "" {
		t.Fatal("no args must add nothing to the open command")
	}
}

func TestRelaunchArgsKeepsFlagsDropsReset(t *testing.T) {
	old := os.Args
	defer func() { os.Args = old }()
	os.Args = []string{"bridge", "--data-dir", "/x", "--reset-password", "--port", "8081"}
	if got, want := relaunchArgs(), []string{"--data-dir", "/x", "--port", "8081"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("relaunchArgs = %v, want %v", got, want)
	}
}
