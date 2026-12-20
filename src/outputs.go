package main

import "fmt"

var TokenKindNames = map[uint64]string{
	KUnknown:     "unknown",
	KLeftParen:   "(",
	KRightParen:  ")",
	KSemi:        ";",
	KComma:       "comma",
	KDettach:     "..",
	KSign:        "=",
	KGenericSign: ":=",
	KString:      "a string",
	KInteger:     "an integer",
	KFloat:       "a float",
	KNil:         "nil",
	KUncert:      "@uncert comptime definition",
	KNullptr:     "a nullptr",
	KAuto:        "auto",
	KUsing:       "using",
	KBool:        "a bool",
	KIdentifier:  "an identifier",
	KEOF:         "EOF",
}

// failure é um erro do código processado: interrompe tudo até a borda da API (ver guard).
type failure string

type defaultOutputs struct{}

var DefaultOutputs defaultOutputs

func (defaultOutputs) Fatal(content any) {
	panic(failure(fmt.Sprint(content)))
}

func (defaultOutputs) Expected(found Token, extra error, expected []uint64) {
	msg := "No extra context"
	if extra != nil {
		msg = extra.Error()
	}

	lastI := len(expected) - 1
	var console string
	for i, kind := range expected {
		if i == lastI && len(expected) > 1 {
			console += " or " + TokenKindNames[kind]
			break
		} else if i > 0 {
			console += ", "
		}

		console += TokenKindNames[kind]
	}

	suffix := ""
	if found.Kind == KIdentifier {
		suffix = fmt.Sprintf("(%s)", found.Lex)
	}

	DefaultOutputs.Fatal(
		fmt.Errorf(
			"%s:%d:%d: was expected %s but was found %s%s.\n~> %s",
			scope.path, scope.line+int(found.Line), found.Col+1,
			console,
			TokenKindNames[found.Kind],
			suffix,
			msg,
		),
	)
}
