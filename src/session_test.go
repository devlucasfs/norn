package main

import (
	"strings"
	"testing"
)

func words(s string) string { return strings.Join(strings.Fields(s), " ") }

func check(t *testing.T, got, want string) {
	t.Helper()
	if words(got) != want {
		t.Errorf("got %q, want %q", words(got), want)
	}
}

func TestMacrosCrossFiles(t *testing.T) {
	open()
	push("main")
	process("@define INNER 1;\nour @define OUTER 2;\n@define SAME 3;", 1)

	push("lib") // os dois tipos de macro de quem importa valem na lib
	check(t, process("INNER OUTER SAME", 1), "1 2 3")
	// e ela pode ter os dela, com os mesmos nomes
	check(t, process("@define SAME 4;\n@define PRIVATE 5;\nour @define PUBLIC 6;\nSAME PRIVATE", 1), "4 5")
	pop()

	check(t, process("PUBLIC PRIVATE SAME", 4), "PUBLIC PRIVATE 3")
	use("lib", false)
	check(t, process("PUBLIC PRIVATE SAME", 4), "6 PRIVATE 3")
	pop()
}

func TestReexport(t *testing.T) {
	open()
	push("main")
	push("a")
	push("b")
	process("our @define B 1;\nour @match { twice x:$identifier } { $x $x }", 1)
	pop()
	use("b", true)
	pop()
	use("a", false)
	check(t, process("B twice z", 1), "1 z z")
}

func TestErrors(t *testing.T) {
	open()
	push("main")
	process("@define A 1;", 1)
	push("lib")
	process("our @define A 2;", 1)
	pop()
	if err := guard(func() { use("lib", false) }); !strings.Contains(err, "conflicts") {
		t.Errorf("no conflict: %q", err)
	}
	err := guard(func() { process("\n@define 5 5;", 10) })
	if !strings.HasPrefix(err, "main:11:") {
		t.Errorf("wrong place: %q", err)
	}
}

// Imports e consts são do Carla: passam como estão.
func TestNotOurs(t *testing.T) {
	open()
	push("main")
	for _, s := range []string{
		`..@import("x");`, `our const io := @import("stdio");`, `our const N := 5;`, "@_start", "@outside { a; }",
	} {
		if got := process(s, 1); got != s {
			t.Errorf("%q became %q", s, got)
		}
	}
}

// Um comentário não é código, nem muda o que vem depois dele.
func TestComments(t *testing.T) {
	for _, c := range [][2]string{
		// a palavra ou o sinal no fim não contam para a linha de baixo
		{"@define X 5;\n-- nota.\nX;", "5;"},
		{"-- nota.\n@define X 5;\nX;", "5;"},
		{"@define X 5;\n-- uma const\nX;", "5;"},
		{"@define X 5;\n-- using\nX;", "5;"},
		// nada dentro dele roda
		{"-- @define X 5;\nX;", "X;"},
		{"a; -- @assert 1 == 2 \"no\";\nb;", "a; b;"},
		{"@define X(N) { N }\nX(a) -- veja X(b), e \"aspas\nX(c)", "a c"},
		{"@define X(N) {\n  N; -- o corpo\n  2;\n}\nX(a)", "a; 2;"},
		// o decremento não é um comentário
		{"@define X 5;\nx--; X;", "x--; 5;"},
		{"@define X 5;\na[i]-- } X", "a[i]-- } 5"},
		{"@define X 5;\nx --; X;", "x --; 5;"},
		{"@define X 5;\nf()--; -- X", "f()--;"},
		// nem o que está num texto ou numa nota
		{"@define X 5;\n\"a -- b\"; X;", "\"a -- b\"; 5;"},
		{"@define X 5;\n\"\\\" -- b\"; X;", "\"\\\" -- b\"; 5;"},
		{"@define X 5;\n`a -- b`; X;", "`a -- b`; 5;"},
		{"@define X 5;\n-- não é \"texto\nX;", "5;"},
		// `//` é um operador
		{"@define X 5;\na // X;", "a // 5;"},
	} {
		open()
		push("main")
		check(t, process(c[0], 1), c[1])
	}

	text := "a; -- é\n  -- b\nc;"
	if got := string(maskComments(text)); len(got) != len(text) || strings.Count(got, "\n") != 2 {
		t.Errorf("the lines moved: %q", got)
	}
	got := string(finalizeFunctions([]byte("int f = fn() { x--; } int g = fn() { 1 }")))
	if !strings.Contains(got, "unfold int f = fn();") || !strings.Contains(got, "unfold int g = fn();") {
		t.Errorf("a function was lost: %q", got)
	}
}
