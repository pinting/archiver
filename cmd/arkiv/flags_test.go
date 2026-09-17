package main

import (
	"flag"
	"reflect"
	"testing"
)

func testFS() (*flag.FlagSet, *string, *bool) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	out := fs.String("o", "default", "output")
	flatten := fs.Bool("flatten", false, "flatten")
	return fs, out, flatten
}

func TestPermuteAllowsFlagsAfterPositionals(t *testing.T) {
	fs, out, flatten := testFS()
	if err := fs.Parse(permute(fs, []string{"3", "-o", "./whole", "--flatten"})); err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if *out != "./whole" {
		t.Fatalf("-o = %q, want ./whole; a flag after a positional was dropped", *out)
	}
	if !*flatten {
		t.Fatal("--flatten after a positional was dropped")
	}
	if got := fs.Args(); !reflect.DeepEqual(got, []string{"3"}) {
		t.Fatalf("positional args = %v, want [3]", got)
	}
}

func TestPermuteKeepsConventionalOrderWorking(t *testing.T) {
	fs, out, flatten := testFS()
	if err := fs.Parse(permute(fs, []string{"-o", "./whole", "-flatten", "3"})); err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if *out != "./whole" || !*flatten {
		t.Fatalf("out=%q flatten=%v", *out, *flatten)
	}
	if got := fs.Args(); !reflect.DeepEqual(got, []string{"3"}) {
		t.Fatalf("positional args = %v", got)
	}
}

func TestPermuteHandlesEqualsForm(t *testing.T) {
	fs, out, _ := testFS()
	if err := fs.Parse(permute(fs, []string{"query", "-o=./dir"})); err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if *out != "./dir" {
		t.Fatalf("-o = %q", *out)
	}
	if got := fs.Args(); !reflect.DeepEqual(got, []string{"query"}) {
		t.Fatalf("args = %v", got)
	}
}

func TestPermuteBoolFlagDoesNotSwallowNextArgument(t *testing.T) {
	fs, out, flatten := testFS()
	if err := fs.Parse(permute(fs, []string{"-flatten", "myquery"})); err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !*flatten {
		t.Fatal("flatten not set")
	}
	if *out != "default" {
		t.Fatalf("-o = %q, want untouched", *out)
	}
	if got := fs.Args(); !reflect.DeepEqual(got, []string{"myquery"}) {
		t.Fatalf("args = %v, want [myquery]; the bool flag swallowed it", got)
	}
}

func TestPermuteStopsAtDoubleDash(t *testing.T) {
	fs, out, _ := testFS()
	if err := fs.Parse(permute(fs, []string{"-o", "dir", "--", "-not-a-flag"})); err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if *out != "dir" {
		t.Fatalf("-o = %q", *out)
	}
	if got := fs.Args(); !reflect.DeepEqual(got, []string{"-not-a-flag"}) {
		t.Fatalf("args = %v, want the literal after --", got)
	}
}

func TestPermuteLeavesQueriesThatLookLikeNothingAlone(t *testing.T) {
	fs, _, _ := testFS()
	if err := fs.Parse(permute(fs, []string{"holiday"})); err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := fs.Args(); !reflect.DeepEqual(got, []string{"holiday"}) {
		t.Fatalf("args = %v", got)
	}
}
