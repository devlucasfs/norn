package main

import (
	"strconv"
	"unicode"
	"unicode/utf8"
)

const (
	KUnknown uint64 = iota
	KLeftParen
	KRightParen
	KSemi
	KComma
	KDettach
	KSign
	KGenericSign
	KString
	KInteger
	KFloat
	KNil
	KBool
	KConst
	KIdentifier
	KStart
	KUncert
	KNullptr
	KAuto
	KUsing
	KEOF
)

const (
	KNone uint64 = iota
	KOperator
	KWords
	KNumeric
)

type Token struct {
	Kind   uint64
	Line   uint64
	Col    uint64
	Offset uint64
	Lex    string
}

type TokenLex struct {
	Data []byte
	Kind uint64
}

func newTokenLex(data string, kind uint64) TokenLex {
	return TokenLex{
		Data: []byte(data),
		Kind: kind,
	}
}

var Tokens []TokenLex

func LexerInit() {
	Tokens = []TokenLex{
		newTokenLex("(", KLeftParen),
		newTokenLex(")", KRightParen),
		newTokenLex(";", KSemi),
		newTokenLex(",", KComma),
		newTokenLex("..", KDettach),
		newTokenLex("=", KSign),
		newTokenLex(":=", KGenericSign),
		newTokenLex("const", KConst),
		newTokenLex("nullptr", KNullptr),
		newTokenLex("using", KUsing),
		newTokenLex("@_start", KStart),
		newTokenLex("@uncert", KUncert),
		newTokenLex("auto", KAuto),
		newTokenLex("false", KBool),
		newTokenLex("true", KBool),
		newTokenLex("nil", KNil),
	}
}

func getCol(file *CarlaFile, start uint64) uint64 {
	col := uint64(0)

	for i := start; i > 0; {
		if file.GapEnd > file.GapStart && i == file.GapEnd {
			i = file.GapStart
			continue
		}
		if file.Content[i-1] == '\n' {
			break
		}

		col++
		i--
	}

	return col
}

func tokenFromBuffer(file *CarlaFile, buff string, start uint64) Token {
	if len(buff) == 0 {
		return Token{}
	}

	for _, token := range Tokens {
		if string(token.Data) == buff {
			return Token{
				Kind:   token.Kind,
				Line:   file.Line,
				Col:    getCol(file, start),
				Offset: start,
				Lex:    buff,
			}
		}
	}

	kind := KIdentifier

	if _, err := strconv.ParseInt(buff, 10, 64); err == nil {
		kind = KInteger
	} else if isPrefixedInt(buff) {
		kind = KInteger
	} else if _, err := strconv.ParseFloat(buff, 64); err == nil {
		kind = KFloat
	}

	return Token{
		Kind:   kind,
		Line:   file.Line,
		Col:    getCol(file, start),
		Offset: start,
		Lex:    buff,
	}
}

// isPrefixedInt reconhece inteiros com prefixo: 0x1F, 0b101, 0o17.
func isPrefixedInt(s string) bool {
	if len(s) < 3 || s[0] != '0' {
		return false
	}

	switch s[1] {
	case 'x', 'X', 'b', 'B', 'o', 'O':
		_, err := strconv.ParseInt(s, 0, 64)
		return err == nil
	}

	return false
}

func isOperatorChar(char rune) bool {
	switch char {
	case '=', '+', '-', '*', '/', '%',
		'<', '>', '!', '&', '|', '^',
		'~', '.', ':':
		return true
	}

	return false
}

func isWordChar(char rune) bool {
	return unicode.IsLetter(char) ||
		unicode.IsDigit(char) ||
		char == '_' ||
		char == '@'
}

func (file *CarlaFile) Back(token Token) {
	file.back = append(file.back, token)
}

func (file *CarlaFile) Next() Token {
	if len(file.back) > 0 {
		result := file.back[len(file.back)-1]
		file.back = file.back[:len(file.back)-1]
		return result
	}

	for file.Position < file.Length {
		char, size := utf8.DecodeRune(file.Content[file.Position:])

		if char == utf8.RuneError && size == 1 {
			size = 1
		}

		if char == ' ' || char == '\t' || char == '\r' {
			file.Position += uint64(size)
			continue
		}

		if char == '\n' {
			file.Position += uint64(size)
			file.Line++
			continue
		}

		start := file.Position

		if unicode.IsLetter(char) || char == '_' || char == '@' {
			file.Position += uint64(size)

			for file.Position < file.Length {
				char, size = utf8.DecodeRune(file.Content[file.Position:])

				if !isWordChar(char) {
					break
				}

				file.Position += uint64(size)
			}

			return tokenFromBuffer(
				file,
				string(file.Content[start:file.Position]),
				start,
			)
		}

		if unicode.IsDigit(char) {
			hasDot := false

			file.Position += uint64(size)

			// prefixo 0x / 0b / 0o: consome os dígitos da base (e '_')
			if char == '0' && file.Position < file.Length {
				prefix := file.Content[file.Position]

				if prefix == 'x' || prefix == 'X' ||
					prefix == 'b' || prefix == 'B' ||
					prefix == 'o' || prefix == 'O' {
					file.Position++

					for file.Position < file.Length {
						c := file.Content[file.Position]

						if !(c == '_' ||
							(c >= '0' && c <= '9') ||
							(c >= 'a' && c <= 'f') ||
							(c >= 'A' && c <= 'F')) {
							break
						}

						file.Position++
					}

					return tokenFromBuffer(
						file,
						string(file.Content[start:file.Position]),
						start,
					)
				}
			}

			for file.Position < file.Length {
				char, size = utf8.DecodeRune(file.Content[file.Position:])

				if unicode.IsDigit(char) {
					file.Position += uint64(size)
					continue
				}

				if char == '.' {
					if hasDot {
						break
					}

					// `0..3`: os dois pontos são o operador de range, não parte do número
					if file.Position+1 < file.Length &&
						file.Content[file.Position+1] == '.' {
						break
					}

					hasDot = true
					file.Position += uint64(size)
					continue
				}

				break
			}

			return tokenFromBuffer(
				file,
				string(file.Content[start:file.Position]),
				start,
			)
		}

		if char == '"' {
			file.Position += uint64(size)

			for file.Position < file.Length {
				char, size = utf8.DecodeRune(file.Content[file.Position:])

				if char == '\\' {
					file.Position += uint64(size)

					if file.Position < file.Length {
						_, escapedSize := utf8.DecodeRune(
							file.Content[file.Position:],
						)

						file.Position += uint64(escapedSize)
					}

					continue
				}

				if char == '"' {
					file.Position += uint64(size)
					break
				}

				file.Position += uint64(size)
			}

			return Token{
				Kind:   KString,
				Line:   file.Line,
				Col:    getCol(file, start),
				Offset: start,
				Lex:    string(file.Content[start:file.Position]),
			}
		}

		if char == '(' {
			file.Position += uint64(size)

			return Token{
				Kind:   KLeftParen,
				Line:   file.Line,
				Col:    getCol(file, start),
				Offset: start,
				Lex:    "(",
			}
		}

		if char == ')' {
			file.Position += uint64(size)

			return Token{
				Kind:   KRightParen,
				Line:   file.Line,
				Col:    getCol(file, start),
				Offset: start,
				Lex:    ")",
			}
		}

		if char == ';' {
			file.Position += uint64(size)

			return Token{
				Kind:   KSemi,
				Line:   file.Line,
				Col:    getCol(file, start),
				Offset: start,
				Lex:    ";",
			}
		}

		if char == ',' {
			file.Position += uint64(size)

			return Token{
				Kind:   KComma,
				Line:   file.Line,
				Col:    getCol(file, start),
				Offset: start,
				Lex:    ",",
			}
		}

		if isOperatorChar(char) {
			file.Position += uint64(size)

			if char == '.' {
				if file.Position < file.Length {
					next, nextSize := utf8.DecodeRune(file.Content[file.Position:])

					if next == '.' {
						file.Position += uint64(nextSize)

						return Token{
							Kind:   KDettach,
							Line:   file.Line,
							Col:    getCol(file, start),
							Offset: start,
							Lex:    "..",
						}
					}
				}

				return Token{
					Kind:   KUnknown,
					Line:   file.Line,
					Col:    getCol(file, start),
					Offset: start,
					Lex:    ".",
				}
			}

			for file.Position < file.Length {
				char, size = utf8.DecodeRune(file.Content[file.Position:])

				if !isOperatorChar(char) {
					break
				}

				file.Position += uint64(size)
			}

			return tokenFromBuffer(
				file,
				string(file.Content[start:file.Position]),
				start,
			)
		}

		file.Position += uint64(size)

		return Token{
			Kind:   KUnknown,
			Line:   file.Line,
			Col:    getCol(file, start),
			Offset: start,
			Lex:    string(file.Content[start:file.Position]),
		}
	}

	return Token{
		Kind:   KEOF,
		Line:   file.Line,
		Col:    0,
		Offset: file.Length,
		Lex:    "",
	}
}
