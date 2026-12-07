package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	semicolonError = "An expression need be finished with a ;"

	// Trava contra @define/@match/@for recursivos (cada expansão reinicia a varredura).
	maxExpansions = 100000
	maxLoopSize   = 1 << 20
)

// Tipos de CarlaFile.Position e CarlaFile.Line (ajuste se forem outros).
type (
	posT  = uint64
	lineT = uint64
)

// Exports guarda o que um arquivo marcou com `our`: é o que sobrevive ao pop
// e fica acessível, pelo namespace, para quem importa a lib.
// Sub guarda os namespaces de `extend lib.a.b { our ... }`.
type Exports struct {
	Name    string // nome da lib (vazio no arquivo principal)
	ID      string // identificador interno do namespace (uuid de 64 bits em hex)
	Path    string // caminho do arquivo da lib
	Defines map[string]string
	Macros  map[string]*Macro
	Consts  map[string]bool   // `our const` que continuam como declaração real (expressão, tipo...)
	All     map[string]string // todos os consts do escopo da lib (our ou não), preenchido ao fim da resolução
	Sub     map[string]*Exports
}

func newExports(name string) *Exports {
	return &Exports{
		Name:    name,
		Defines: map[string]string{},
		Macros:  map[string]*Macro{},
		Consts:  map[string]bool{},
		Sub:     map[string]*Exports{},
	}
}

var (
	Ginfo *Info

	// Estado com escopo: resolveScoped salva e restaura (o "pop").
	Defines    = map[string]string{}
	Macros     = map[string]*Macro{}
	Matches    = map[string][]*MatchRule{} // regras de @match, por token âncora
	nsLibs     = map[string]*Exports{}     // libs importadas neste escopo, por uuid
	ourExports = newExports("")            // destino dos `our` neste escopo
	curNS      []string                    // namespace do `extend` em que o Runner está

	// Estado global da compilação.
	alreadyDidImport = map[string]bool{}    // arquivos já importados (set: busca O(1))
	libCache         = map[string]*Exports{} // libs já resolvidas, por caminho
	usedIDs          = map[string]bool{}
	expansions       int

	// Quem importou quem (por caminho): importer -> imported. Vale para
	// `..@import` e para `const x := @import`, e é preenchido na hora do import.
	// Serve para o import não vazar: um símbolo só é visível para quem importou
	// o arquivo diretamente.
	fnImports = map[string]map[string]bool{}
	libByID   = map[string]*Exports{} // libs com namespace, pelo id interno
	// `our ..@import("x")`: o que o arquivo reexporta para quem o importa
	fnReexports = map[string]map[string]bool{}
	typeOwners  = map[string][]string{} // nome de tipo -> caminhos que o declaram
	curFile     string                  // arquivo (pelos @pushfile/@popfile) em que o Runner está
	// arquivo base da resolução em andamento (o Runner começa nele a cada passada)
	resolveBase string

	pragmaAlways = regexp.MustCompile(`^@pragma\s+always$`)
	outsideDown  = regexp.MustCompile(`^@outside\s+down(\s|\{|;|$)`)
	outsideUp = regexp.MustCompile(`^@outside(\s|\{|;|$)`)

	// Tokens depois dos quais um identificador nunca é trocado por um define/macro.
	noDefineAfter = []string{"using", "ns_using", "const", "."}

	errSemi        = errors.New(semicolonError)
	errImport      = parenErr("import")
	errUncert      = parenErr("uncert")
	errConstName   = errors.New("A const need an identifier.")
	errNamespaceID = errors.New("@import namespace needs an identifier after '.'")
	errConstMember = errors.New("A const value needs an identifier after '.'")
	errDefineName  = errors.New("@define needs an identifier as its name.")
	errMatch       = errors.New("@match needs two blocks: @match { pattern } { template }")
	errEmbed       = errors.New(`@embed is a builtin that needs a path in parentheses: @embed("./file")`)
	errAssert      = errors.New("@assert needs a condition: @assert COND \"message\";")
	errExport      = errors.New("@export needs one of: @export *  |  @export { a, b, c }  |  @export * except { a, b, c }")

	errDefineValue = errors.New("@define NAME value; only accepts a literal (string, number, bool, nil) or a Norn value starting with '@'. Use @define NAME { ... } for arbitrary code.")
	errRedefName   = errors.New("@redef needs an identifier as its name.")
	errUndefName   = errors.New("@undef needs an identifier as its name.")
	errIfBlock     = errors.New("@if/@elseif/@else need a block in { }")
	errIfCond      = errors.New("@if/@elseif needs a condition before its { }")
)

// ---------------------------------------------------------------- helpers

func parenErr(name string) error {
	return fmt.Errorf("@%s is an builtin statement who needs parenthesis to be used, as a function", name)
}

func fatalf(format string, args ...any) {
	DefaultOutputs.Fatal(fmt.Errorf(format, args...))
}

// replace agenda a troca do trecho [start, end) por code.
func replace(file *CarlaFile, start, end Token, code string) {
	file.Slice = append(file.Slice, ReplaceTokens{Start: start, End: end, Code: code})
}

// span devolve uma cópia de t com a coluna e o offset avançados em n (para marcar o fim de um token).
func span(t Token, n int) Token {
	t.Col += uint64(n)
	t.Offset += uint64(n)
	return t
}

// replaceKeep é o replace das expansões/reduções de macro: mantém as linhas do
// resto do arquivo onde estavam no arquivo base.
//   - encolheu (o trecho tinha mais linhas que o código novo): completa com
//     quebras de linha, então a linha física já fica certa, sem depender do lexer;
//   - cresceu (o código novo tem mais linhas): termina com ` @addlines -N`, e o
//     lexer soma -N ao contador de linhas dali em diante.
//
// Usa Token.Line: a diferença entre o primeiro e o último token do trecho.
func replaceKeep(file *CarlaFile, start, end Token, code string) {
	delta := (int(end.Line) - int(start.Line)) - strings.Count(code, "\n")

	switch {
	case delta > 0:
		code += strings.Repeat("\n", delta)
	case delta < 0:
		code += " @addlines " + strconv.Itoa(delta) + " "
	}
	replace(file, start, end, code)
}

func peek(file *CarlaFile) Token {
	t := file.Next()
	file.Back(t)
	return t
}

func trimQuotes(s string) string { return s[1 : len(s)-1] }

func expectValue(file *CarlaFile) Token {
	return AssertExpect(file, nil, KIdentifier, KString, KInteger, KBool, KNil, KFloat)
}

func expectLex(file *CarlaFile, lex string, err error) Token {
	t := file.Next()
	if t.Lex != lex {
		DefaultOutputs.Fatal(err)
	}
	return t
}

// parenString lê `( "texto" )` e devolve o token da string.
func parenString(file *CarlaFile, err error) Token {
	AssertExpect(file, err, KLeftParen)
	str := AssertExpect(file, err, KString)
	AssertExpect(file, err, KRightParen)
	return str
}

func bump(what string) {
	if expansions++; expansions > maxExpansions {
		fatalf("%s: expansion limit (%d) exceeded, is something recursive?", what, maxExpansions)
	}
}

// newNamespaceID gera o nome do tipo de um namespace: 64 bits aleatórios em
// hexadecimal. O "_" na frente existe só porque um identificador não pode
// começar com dígito.
func newNamespaceID() string {
	for {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			fatalf("can't generate a namespace id: %v", err)
		}

		id := "_" + hex.EncodeToString(b[:])
		if !usedIDs[id] {
			usedIDs[id] = true
			return id
		}
	}
}

// ---------------------------------------------------------------- tokens

func isOpen(s string) bool  { return s == "(" || s == "[" || s == "{" }
func isClose(s string) bool { return s == ")" || s == "]" || s == "}" }

func isDollarName(t Token) bool { return len(t.Lex) > 1 && t.Lex[0] == '$' }

func wordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// glued diz se b começa exatamente onde a termina (sem espaço no meio).
func glued(a, b Token) bool { return b.Col == a.Col+uint64(len(a.Lex)) }

var mergeable = map[string]bool{
	"::": true, "->": true, "=>": true, "..": true, "..=": true, "...": true, "##": true,
}

// normalize cola de volta os símbolos que o lexer possa ter separado
// (`::`, `->`, `..`, `..=`, `##`) e junta `$` + identificador em um token só.
func normalize(in []Token) []Token {
	out := make([]Token, 0, len(in))
	for _, t := range in {
		if n := len(out); n > 0 && glued(out[n-1], t) {
			last := out[n-1]

			if mergeable[last.Lex+t.Lex] {
				out[n-1].Lex += t.Lex
				continue
			}
			if last.Lex == "$" && t.Kind == KIdentifier {
				out[n-1].Lex += t.Lex
				out[n-1].Kind = KIdentifier
				continue
			}
		}
		out = append(out, t)
	}
	return out
}

// emitter monta código a partir de pedaços, só colocando espaço onde precisa
// (dois tokens colados no fonte continuam colados, exceto palavra com palavra).
// `$x` colado em outra coisa cola o resultado (x$i -> x4), assim como `##`.
type emitter struct {
	b       strings.Builder
	prevSrc Token
	prev    string
	started bool
	paste   bool
}

func (e *emitter) putSpan(text string, first, last Token) {
	if text == "" {
		return
	}

	if e.started && !e.paste {
		space := true
		if glued(e.prevSrc, first) {
			force := isDollarName(first) || isDollarName(e.prevSrc)
			space = !force && wordByte(e.prev[len(e.prev)-1]) && wordByte(text[0])
		}
		if space {
			e.b.WriteByte(' ')
		}
	}

	e.b.WriteString(text)
	e.prev, e.prevSrc, e.started, e.paste = text, last, true, false
}

func (e *emitter) put(text string, src Token) { e.putSpan(text, src, src) }

// tight escreve text sem espaço antes (separadores de repetição).
func (e *emitter) tight(text string) {
	e.b.WriteString(text)
	if text != "" {
		e.prev, e.started, e.paste = text, true, false
	}
	e.prevSrc = Token{Col: ^uint64(0)}
}

func joinTokens(toks []Token) string {
	var e emitter
	for _, t := range toks {
		e.put(t.Lex, t)
	}
	return e.b.String()
}

// readGroup lê tokens até o fecho que casa com open (já consumido).
func readGroup(file *CarlaFile, open Token) ([]Token, Token) {
	return readGroupFn(func() Token { return file.Next() }, open)
}

// readGroupFn é o readGroup sobre qualquer fonte de tokens (o arquivo ou o
// corpo de um @define).
func readGroupFn(next func() Token, open Token) ([]Token, Token) {
	closeLex := map[string]string{"(": ")", "[": "]", "{": "}"}[open.Lex]

	var toks []Token
	for depth := 1; ; {
		t := next()

		switch {
		case t.Kind == KEOF:
			fatalf("unterminated '%s'", open.Lex)
		case t.Lex == open.Lex:
			depth++
		case t.Lex == closeLex:
			if depth--; depth == 0 {
				return toks, t
			}
		}
		toks = append(toks, t)
	}
}

// readUntilSemi lê tokens até um ';' fora de qualquer (), [] ou {}.
func readUntilSemi(file *CarlaFile) ([]Token, Token) {
	var toks []Token
	depth := 0

	for {
		t := file.Next()

		switch {
		case t.Kind == KEOF:
			DefaultOutputs.Fatal(errSemi)
		case isOpen(t.Lex):
			depth++
		case isClose(t.Lex):
			depth--
		case t.Lex == ";" && depth <= 0:
			return toks, t
		}
		toks = append(toks, t)
	}
}

// splitTop divide por vírgulas fora de agrupamentos. Um item que começa com `|`
// é uma tupla e vai até o próximo `|` (as vírgulas de dentro não dividem).
func splitTop(toks []Token) [][]Token {
	var parts [][]Token
	var cur []Token
	depth, inTuple := 0, false

	for _, t := range toks {
		switch {
		case inTuple:
			inTuple = t.Lex != "|"
		case len(cur) == 0 && depth == 0 && t.Lex == "|":
			inTuple = true
		case isOpen(t.Lex):
			depth++
		case isClose(t.Lex):
			depth--
		case t.Lex == "," && depth == 0:
			if len(cur) > 0 {
				parts = append(parts, cur)
			}
			cur = nil
			continue
		}
		cur = append(cur, t)
	}

	if len(cur) > 0 {
		parts = append(parts, cur)
	}
	return parts
}

// ---------------------------------------------------------------- stream com backtracking

// fileStream lê tokens do arquivo com lookahead ilimitado. Ao terminar é
// obrigatório chamar Commit (o arquivo fica logo depois do último token
// consumido) ou Abort (o arquivo volta para onde estava).
type fileStream struct {
	file  *CarlaFile
	buf   []Token
	marks []func() // marks[k] restaura o arquivo para "depois de k tokens"
	idx   int
}

func snapshot(file *CarlaFile) func() {
	pos, line := file.Position, file.Line
	return func() { file.Position, file.Line = pos, line }
}

func newFileStream(file *CarlaFile) *fileStream {
	return &fileStream{file: file, marks: []func(){snapshot(file)}}
}

func (s *fileStream) Peek() Token {
	for len(s.buf) <= s.idx {
		s.buf = append(s.buf, s.file.Next())
		s.marks = append(s.marks, snapshot(s.file))
	}
	return s.buf[s.idx]
}

func (s *fileStream) Next() Token {
	t := s.Peek()
	if t.Kind != KEOF {
		s.idx++
	}
	return t
}

func (s *fileStream) Mark() int   { return s.idx }
func (s *fileStream) Reset(i int) { s.idx = i }
func (s *fileStream) Commit()     { s.marks[s.idx]() }
func (s *fileStream) Abort()      { s.marks[0]() }

// Last devolve o último token consumido.
func (s *fileStream) Last() (Token, bool) {
	if s.idx == 0 {
		return Token{}, false
	}
	return s.buf[s.idx-1], true
}

// group consome um agrupamento inteiro, delimitadores incluídos.
func (s *fileStream) group() ([]Token, bool) {
	toks := []Token{s.Next()}

	for depth := 1; depth > 0; {
		t := s.Next()
		if t.Kind == KEOF {
			return nil, false
		}

		toks = append(toks, t)
		if isOpen(t.Lex) {
			depth++
		} else if isClose(t.Lex) {
			depth--
		}
	}
	return toks, true
}

var terminators = map[string]bool{",": true, ";": true, ")": true, "]": true, "}": true}

// run consome tokens até um terminador (ou stop) fora de agrupamentos.
func (s *fileStream) run(stops map[string]bool) []Token {
	var toks []Token

	for {
		t := s.Peek()
		if t.Kind == KEOF || stops[t.Lex] || terminators[t.Lex] {
			return toks
		}

		if isOpen(t.Lex) {
			g, ok := s.group()
			if !ok {
				return toks
			}
			toks = append(toks, g...)
			continue
		}
		toks = append(toks, s.Next())
	}
}

// ---------------------------------------------------------------- tipos de fragmento

// Spec descreve o que um argumento (ou binding de @match) aceita:
//
//	identifier, literal, string, int, token, tt, block, type, expr, any
//	|literal, expr|   tupla
//	[]T               variadico: zero ou mais T separados por vírgula
type Spec struct {
	Kind  string
	Tuple bool
	Elems []Spec
	Item  *Spec
}

var kinds = map[string]bool{
	"identifier": true, "literal": true, "string": true, "int": true, "token": true,
	"tt": true, "block": true, "type": true, "expr": true, "any": true,
}

func parseSpec(s *fileStream, inTuple bool) Spec {
	t := s.Next()

	switch {
	case t.Lex == "[]" || t.Lex == "[":
		if inTuple {
			fatalf("a variadic ([]T) can't be inside a tuple")
		}
		if t.Lex == "[" && s.Next().Lex != "]" {
			fatalf("expected ']' after '['")
		}

		item := Spec{Kind: "any"}
		if n := s.Peek(); n.Kind == KIdentifier || n.Lex == "|" || n.Lex == "||" {
			item = parseSpec(s, false)
		}
		return Spec{Item: &item}

	case t.Lex == "||":
		return Spec{Tuple: true}

	case t.Lex == "|":
		sp := Spec{Tuple: true}
		for {
			sp.Elems = append(sp.Elems, parseSpec(s, true))

			n := s.Next()
			if n.Lex == "|" {
				return sp
			}
			if n.Lex != "," {
				fatalf("expected ',' or '|' inside a tuple type, got '%s'", n.Lex)
			}
		}

	case t.Kind == KIdentifier && kinds[t.Lex]:
		return Spec{Kind: t.Lex}
	}

	fatalf("unknown fragment type '%s' (use identifier, literal, string, int, token, tt, block, type, expr, any, |a, b| or []T)", t.Lex)
	return Spec{}
}

// Val é um valor casado: um trecho de tokens, uma tupla ou uma lista.
type Val struct {
	Toks  []Token
	Items []Val
	Tuple bool
	List  bool
}

func joinVals(items []Val) string {
	parts := make([]string, len(items))
	for i, it := range items {
		parts[i] = it.String()
	}
	return strings.Join(parts, ", ")
}

func (v Val) String() string {
	switch {
	case v.Tuple:
		return "|" + joinVals(v.Items) + "|"
	case v.List:
		return joinVals(v.Items)
	}
	return joinTokens(v.Toks)
}

func withStop(stops map[string]bool, extra ...string) map[string]bool {
	out := make(map[string]bool, len(stops)+len(extra))
	for k := range stops {
		out[k] = true
	}
	for _, k := range extra {
		out[k] = true
	}
	return out
}

func matchSpec(s *fileStream, sp Spec, stops map[string]bool) (Val, bool) {
	switch {
	case sp.Item != nil:
		v := Val{List: true}
		inner := withStop(stops, ",")

		for {
			t := s.Peek()
			if t.Kind == KEOF || isClose(t.Lex) || t.Lex == ";" || (stops[t.Lex] && t.Lex != ",") {
				break
			}

			item, ok := matchSpec(s, *sp.Item, inner)
			if !ok {
				return Val{}, false
			}
			v.Items = append(v.Items, item)

			if s.Peek().Lex != "," {
				break
			}
			s.Next()
		}
		return v, true

	case sp.Tuple:
		if t := s.Peek(); t.Lex == "||" && len(sp.Elems) == 0 {
			s.Next()
			return Val{Tuple: true}, true
		}
		if s.Peek().Lex != "|" {
			return Val{}, false
		}
		s.Next()

		v := Val{Tuple: true}
		inner := withStop(stops, "|", ",")

		for i, e := range sp.Elems {
			if i > 0 {
				if s.Peek().Lex != "," {
					return Val{}, false
				}
				s.Next()
			}

			item, ok := matchSpec(s, e, inner)
			if !ok {
				return Val{}, false
			}
			v.Items = append(v.Items, item)
		}

		if s.Next().Lex != "|" {
			return Val{}, false
		}
		return v, true
	}

	return matchAtom(s, sp.Kind, stops)
}

func matchAtom(s *fileStream, kind string, stops map[string]bool) (Val, bool) {
	t := s.Peek()

	switch kind {
	case "identifier":
		if t.Kind != KIdentifier {
			return Val{}, false
		}
		return Val{Toks: []Token{s.Next()}}, true

	case "string":
		if t.Kind != KString {
			return Val{}, false
		}
		return Val{Toks: []Token{s.Next()}}, true

	case "int":
		if t.Kind != KInteger {
			return Val{}, false
		}
		return Val{Toks: []Token{s.Next()}}, true

	case "literal":
		var toks []Token
		if t.Lex == "-" {
			toks = append(toks, s.Next())
			t = s.Peek()
		}

		switch t.Kind {
		case KString, KInteger, KFloat, KBool, KNil:
			return Val{Toks: append(toks, s.Next())}, true
		}
		return Val{}, false

	case "token":
		if t.Kind == KEOF || isClose(t.Lex) {
			return Val{}, false
		}
		return Val{Toks: []Token{s.Next()}}, true

	case "tt":
		if t.Kind == KEOF || isClose(t.Lex) {
			return Val{}, false
		}
		if isOpen(t.Lex) {
			g, ok := s.group()
			return Val{Toks: g}, ok
		}
		return Val{Toks: []Token{s.Next()}}, true

	case "block":
		if t.Lex != "{" {
			return Val{}, false
		}
		g, ok := s.group()
		return Val{Toks: g}, ok

	case "type":
		return matchType(s)

	case "expr":
		toks := s.run(stops)
		return Val{Toks: toks}, len(toks) > 0

	case "any":
		return Val{Toks: s.run(stops)}, true
	}

	fatalf("unknown fragment type '%s'", kind)
	return Val{}, false
}

// matchType reconhece um tipo: prefixos (* & ? [] [N]) e depois uma tupla
// `|a, b|` ou um caminho a.b.c com `<...>` opcional. É uma aproximação: se a
// sintaxe de tipos do Carla for mais rica, é só aqui que precisa mudar.
func matchType(s *fileStream) (Val, bool) {
	var toks []Token

prefix:
	for {
		switch t := s.Peek(); {
		case t.Lex == "*" || t.Lex == "&" || t.Lex == "?" || t.Lex == "[]":
			toks = append(toks, s.Next())
		case t.Lex == "[":
			g, ok := s.group()
			if !ok {
				return Val{}, false
			}
			toks = append(toks, g...)
		default:
			break prefix
		}
	}

	switch t := s.Peek(); {
	case t.Lex == "||":
		toks = append(toks, s.Next())

	case t.Lex == "|":
		toks = append(toks, s.Next())
		for {
			n := s.Peek()
			if n.Kind == KEOF {
				return Val{}, false
			}

			if isOpen(n.Lex) {
				g, ok := s.group()
				if !ok {
					return Val{}, false
				}
				toks = append(toks, g...)
				continue
			}

			toks = append(toks, s.Next())
			if n.Lex == "|" {
				break
			}
		}

	case t.Kind == KIdentifier:
		toks = append(toks, s.Next())

		for s.Peek().Lex == "." {
			toks = append(toks, s.Next())

			id := s.Next()
			if id.Kind != KIdentifier {
				return Val{}, false
			}
			toks = append(toks, id)
		}

		if s.Peek().Lex == "<" {
			for depth := 0; ; {
				n := s.Next()
				if n.Kind == KEOF {
					return Val{}, false
				}
				toks = append(toks, n)

				switch n.Lex {
				case "<":
					depth++
				case ">":
					depth--
				case ">>":
					depth -= 2
				}
				if depth <= 0 {
					break
				}
			}
		}

	default:
		return Val{}, false
	}

	return Val{Toks: toks}, true
}

// ---------------------------------------------------------------- escopo

// resolveScoped resolve text com Defines/Macros/libs próprios e restaura os
// anteriores no fim (o pop). O que for marcado com `our` vai para mod.
// Dentro da lib, o nome dela vale o uuid (`extend lib.a { ... }` e `lib.x`).
func resolveScoped(path, text string, mod *Exports) []byte {
	savedDefines, savedMacros, savedMatches := Defines, Macros, Matches
	savedLibs, savedOur, savedNS := nsLibs, ourExports, curNS
	savedBase := resolveBase

	resolveBase = path
	Defines = map[string]string{}
	Macros = map[string]*Macro{}
	Matches = map[string][]*MatchRule{}
	nsLibs = map[string]*Exports{}
	ourExports, curNS = mod, nil

	if mod.ID != "" {
		if mod.Name != "" {
			Defines[mod.Name] = mod.ID
		}
		nsLibs[mod.ID] = mod
	}

	defer func() {
		Defines, Macros, Matches = savedDefines, savedMacros, savedMatches
		nsLibs, ourExports, curNS = savedLibs, savedOur, savedNS
		resolveBase = savedBase
	}()

	file := NewCarlaFile(path)
	file.Content = []byte(text)

	resolved := ResolveFile(&file)
	mod.All = Defines // todos os consts da lib: `ns.CONST` vale mesmo sem `our`

	// ainda dentro do escopo (nsLibs da lib): o passo final precisa dele
	return finalizeFunctions(resolved, path, false)
}

// DefineConst registra uma const em Defines; com our, também a exporta.
// Recusa auto-referência, que faria o ResolveFile entrar em loop infinito.
func DefineConst(name, target string, our bool) {
	if name == target {
		fatalf("const '%s' refers to itself", name)
	}

	Defines[name] = target
	if our {
		ourScope().Defines[name] = target
	}
}

// ourScope devolve onde um `our` feito agora deve ser exportado: a raiz da lib
// ou, dentro de `extend lib.a.b { ... }`, o namespace a.b (o nome da própria
// lib, ou o uuid dela, no começo do caminho é ignorado).
func ourScope() *Exports {
	e, path := ourExports, curNS
	if len(path) > 0 && (path[0] == e.Name || (e.ID != "" && path[0] == e.ID)) {
		path = path[1:]
	}

	for _, name := range path {
		if e.Sub[name] == nil {
			e.Sub[name] = newExports("")
		}
		e = e.Sub[name]
	}
	return e
}

// extendFrame é um nó de uma pilha encadeada imutável: copiar o nsTracker é
// O(1) e os snapshots do Runner nunca enxergam mudanças posteriores.
type extendFrame struct {
	path   []string
	depth  int
	parent *extendFrame
}

// nsTracker acompanha, token a token, em qual bloco `extend a.b { ... }` o Runner está.
// É um valor barato de copiar (ver scanState).
type nsTracker struct {
	depth   int
	frames  *extendFrame
	path    []string
	pending bool // viu `extend` e ainda está lendo o caminho
}

func (t *nsTracker) current() []string {
	if t.frames != nil {
		return t.frames.path
	}
	return nil
}

func (t *nsTracker) feed(tok Token) {
	switch {
	case tok.Lex == "extend":
		t.pending, t.path = true, nil
	case t.pending && tok.Lex == ".":
	case t.pending && tok.Kind == KIdentifier:
		// capacidade fixada: o append sempre copia, então snapshots antigos
		// que compartilham o array nunca são sobrescritos
		t.path = append(t.path[:len(t.path):len(t.path)], tok.Lex)
	case tok.Lex == "{":
		t.depth++
		if t.pending {
			t.frames = &extendFrame{path: t.path, depth: t.depth, parent: t.frames}
		}
		t.pending = false
	case tok.Lex == "}":
		if t.frames != nil && t.frames.depth == t.depth {
			t.frames = t.frames.parent
		}
		t.depth--
	default:
		t.pending = false
	}
}

// ---------------------------------------------------------------- paths e conteúdo

func ValidatePath(filename string) string {
	if strings.HasPrefix(filename, "./") {
		relative := filepath.Join(filepath.Dir(Ginfo.Main), filename)

		path, err := filepath.Abs(relative)
		if err != nil {
			fatalf("%s isn't a valid file path", filename)
		}
		if _, err := os.Stat(path); err != nil {
			fatalf("%s isn't a existent file : %s", relative, path)
		}
		return path
	}

	path := filepath.Join(os.Getenv("HOME"), ".carla", "libs", filename+".crl")
	if _, err := os.Stat(path); err != nil {
		fatalf("%s isn't a existent library", path)
	}
	return path
}

func GetFileContent(path string, bypass bool) string {
	if !bypass && alreadyDidImport[path] {
		return ""
	}

	content, _ := os.ReadFile(path)
	text := string(content)

	if first, rest, _ := strings.Cut(text, "\n"); pragmaAlways.MatchString(first) {
		return rest
	}

	if !bypass {
		alreadyDidImport[path] = true
	}
	return text
}

func libName(path string) string {
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}

// ---------------------------------------------------------------- leitura de blocos

// blockScanner acompanha chaves, strings e comentários linha a linha.
type blockScanner struct {
	inComment, started bool
	depth              int
}

// done diz se o bloco (ou a declaração sem chaves terminada em ';') acabou nesta linha.
func (s *blockScanner) done(line string) bool {
	var quote byte

scan:
	for i := 0; i < len(line); i++ {
		c := line[i]
		var next byte
		if i+1 < len(line) {
			next = line[i+1]
		}

		switch {
		case s.inComment:
			if c == '*' && next == '/' {
				s.inComment = false
				i++
			}
		case quote != 0:
			if c == '\\' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '/' && next == '/':
			break scan
		case c == '/' && next == '*':
			s.inComment = true
			i++
		case c == '"' || c == '\'':
			quote = c
		case c == '{':
			s.started = true
			s.depth++
		case c == '}':
			s.depth--
		}
	}

	return s.started && s.depth <= 0 || !s.started && strings.HasSuffix(strings.TrimSpace(line), ";")
}

// readLines acumula linhas a partir de i até done devolver true.
func readLines(lines []string, i int, done func(line string) bool) (string, int) {
	var b strings.Builder

	for ; i < len(lines); i++ {
		b.WriteString(lines[i])
		b.WriteByte('\n')

		if done(lines[i]) {
			break
		}
	}
	return b.String(), i
}

func readBlock(lines []string, i int) (string, int) {
	var s blockScanner
	return readLines(lines, i, s.done)
}

func blockBody(block string) string {
	start, end := strings.Index(block, "{"), strings.LastIndex(block, "}")
	if start < 0 || end <= start {
		return ""
	}

	body := strings.Trim(block[start+1:end], "\n")
	if strings.TrimSpace(body) == "" {
		return ""
	}
	return body + "\n"
}

func readOutside(lines []string, i int) (string, int) {
	if !strings.Contains(lines[i], "{") && !strings.HasSuffix(strings.TrimSpace(lines[i]), ";") {
		j := i + 1
		for j < len(lines) && strings.TrimSpace(lines[j]) == "" {
			j++
		}
		if j >= len(lines) || !strings.HasPrefix(strings.TrimSpace(lines[j]), "{") {
			return "", i
		}
	}

	block, end := readBlock(lines, i)
	return blockBody(block), end
}

func isDirective(trimmed, name string) bool {
	rest, ok := strings.CutPrefix(trimmed, name)
	return ok && (rest == "" || strings.IndexByte(" \t{", rest[0]) >= 0)
}

// matchingPop acha o @popfile que fecha o @pushfile da linha i.
func matchingPop(lines []string, i int) int {
	depth := 0
	for j := i; j < len(lines); j++ {
		switch trimmed := strings.TrimSpace(lines[j]); {
		case isDirective(trimmed, "@pushfile"):
			depth++
		case isDirective(trimmed, "@popfile"):
			if depth--; depth == 0 {
				return j
			}
		}
	}
	return len(lines)
}

// wrapFile embrulha body no par @pushfile/@popfile (se body não for vazio).
func wrapFile(w *strings.Builder, header, body string) {
	if strings.TrimSpace(body) == "" {
		return
	}

	w.WriteString(header + "\n" + body)
	if !strings.HasSuffix(body, "\n") {
		w.WriteByte('\n')
	}
	w.WriteString("@popfile\n")
}

// ExtractNamespaceBlocks separa o conteúdo de um arquivo importado em:
//
//	up      @outside { ... }        (vai antes do resto)
//	outside @outside down { ... }   (vai depois do resto)
//	inside  todo o resto
//
// Regiões @pushfile/@popfile são tratadas recursivamente e continuam
// balanceadas em cada uma das três partes.
func ExtractNamespaceBlocks(content string) (up, outside, inside string) {
	var upB, outB, inB strings.Builder
	lines := strings.Split(content, "\n")

	i := 0
	emit := func(w *strings.Builder, read func([]string, int) (string, int)) {
		var s string
		s, i = read(lines, i)
		w.WriteString(s)
	}

	for ; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])

		switch {
		case isDirective(trimmed, "@pushfile"):
			end := matchingPop(lines, i)
			u, o, in := ExtractNamespaceBlocks(strings.Join(lines[i+1:end], "\n"))

			wrapFile(&upB, lines[i], u)
			wrapFile(&outB, lines[i], o)
			wrapFile(&inB, lines[i], in)
			i = end
		case outsideDown.MatchString(trimmed):
			emit(&outB, readOutside)
		case outsideUp.MatchString(trimmed):
			emit(&upB, readOutside)
		default:
			inB.WriteString(lines[i])
			inB.WriteByte('\n')
		}
	}

	return upB.String(), outB.String(), inB.String()
}

// ---------------------------------------------------------------- imports

func pushFile(path string) string { return "@pushfile \"" + path + "\"\n" }

const popFile = "@popfile\n"

// importUnit gera o código de uma lib importada com namespace. O arquivo é
// resolvido em escopo próprio (o que não for `our` morre ali) e entra inline,
// sem wrapper: as funções mantêm o nome (`ns.soma` vira `soma`, ver
// finalizeFunctions) e só podem ser usadas pelo namespace.
//
//	@pushfile "path"
//	<@outside>
//	<resto>
//	<@outside down>
//	@popfile
func importUnit(path string, mod *Exports) string {
	resolved := resolveScoped(path, GetFileContent(path, true), mod)
	scopedLibs[path] = true // o que está dentro já foi conferido no escopo da lib

	up, outside, inside := ExtractNamespaceBlocks(string(resolved))

	return " " + pushFile(path) + up + inside + outside + popFile
}

// ConstImportNamespace trata `const ns := @import("lib").a.b;`.
// A lib ganha um id interno (64 bits, hex) e o único define gerado é
// ns -> id(.a.b). O que for `our` fica em libCache e passa a ser acessível como
// ns.nome; as funções que ela exporta, como ns.funcao (ver finalizeFunctions).
// Quantos namespaces forem, o arquivo entra uma vez só.
func ConstImportNamespace(file *CarlaFile, namespace, str string, fields []string, _const, semi Token, our bool) {
	filePath := ValidatePath(trimQuotes(str))
	lib := libName(filePath)

	recordImport(curFile, filePath) // antes de resolver: o Runner da lib muda curFile

	if namespace == lib {
		fatalf("const '%s' can't have the same name as the imported lib '%s'", namespace, lib)
	}

	code := ""
	mod := libCache[filePath]

	if mod == nil {
		if alreadyDidImport[filePath] {
			fatalf("'%s' was already imported without a namespace, it can't also be imported as '%s'", lib, namespace)
		}

		mod = newExports(lib)
		mod.ID = newNamespaceID()
		mod.Path = filePath
		libByID[mod.ID] = mod
		libCache[filePath] = mod // antes de resolver, para imports circulares não entrarem em loop

		code = importUnit(filePath, mod)
	}

	nsLibs[mod.ID] = mod

	// Vários namespaces podem apontar para o mesmo arquivo (o código entra uma
	// vez só): todos eles ficam registrados, para a mensagem de erro.
	fl := getFnLib(filePath)
	fl.Namespaced = true
	if !slices.Contains(fl.Aliases, namespace) {
		fl.Aliases = append(fl.Aliases, namespace)
	}

	target := mod.ID
	if len(fields) > 0 {
		target += "." + strings.Join(fields, ".")
	}
	DefineConst(namespace, target, our)

	replace(file, _const, span(semi, 1), code)
}

// DettachImport trata `..@import("lib");`: o arquivo entra inline, no escopo
// de quem importa. @outside/@outside down continuam valendo (a parte "up" vem
// antes, a "down" depois), mas `using`/`extend` ficam onde estavam.
func DettachImport(file *CarlaFile, str string, dettach, semi Token, our bool) {
	path := ValidatePath(trimQuotes(str))

	// registrado mesmo se o arquivo já entrou antes (content == ""): quem
	// importa explicitamente passa a enxergar os símbolos dele
	recordImport(curFile, path)
	if our {
		recordReexport(curFile, path)
	}

	code := ""
	if content := GetFileContent(path, false); content != "" {
		up, outside, inside := ExtractNamespaceBlocks(content)
		code = " " + pushFile(path) + up + inside + outside + popFile
	}

	replace(file, dettach, span(semi, 1), code)
}

// ---------------------------------------------------------------- const

func ConstImport(file *CarlaFile, name, _const Token, our bool) {
	str := parenString(file, errImport)

	var path []string
	next := file.Next()
	for ; next.Lex == "."; next = file.Next() {
		path = append(path, AssertExpect(file, errNamespaceID, KIdentifier).Lex)
	}
	file.Back(next)

	semi := AssertExpect(file, errSemi, KSemi)
	ConstImportNamespace(file, name.Lex, str.Lex, path, _const, semi, our)
}

// exportPlainConst trata um `our const` que não vira define: a declaração
// continua no código (o `our` some) e o nome fica exportado, para que
// `ns.NOME` vire `NOME`, como nas funções.
func exportPlainConst(file *CarlaFile, our, name Token) {
	ourScope().Consts[name.Lex] = true
	replace(file, our, span(our, len(our.Lex)), "")
}

// ConstExpr trata `const x := <expressão>;`: a expressão inteira, até o ';',
// vira o valor de x e é colada onde x for usado (como um @define). Nomes que
// já são const são trocados na hora, para o valor continuar válido fora do
// escopo da lib (`our const b := a.x;` exporta o valor final de a).
func ConstExpr(file *CarlaFile, name, _const Token, our bool) {
	body, semi := readUntilSemi(file)
	if len(body) == 0 {
		fatalf("const '%s' needs a value", name.Lex)
	}
	body = normalize(body)

	var e emitter
	for i, t := range body {
		text := t.Lex

		if t.Kind == KIdentifier && !(i > 0 && body[i-1].Lex == ".") {
			if t.Lex == name.Lex {
				fatalf("const '%s' refers to itself", name.Lex)
			}
			if target, ok := Defines[t.Lex]; ok {
				text = target
			}
		}
		e.put(text, t)
	}

	DefineConst(name.Lex, e.b.String(), our)
	replaceKeep(file, _const, span(semi, 1), "")
}

// PConst trata `const ...`. Em `our const`, data é o token `our`, para que ele
// seja removido junto com a declaração.
func PConst(file *CarlaFile, data Token, our bool) {
	name := AssertExpect(file, errConstName, KIdentifier)
	if AssertExpect(file, nil, KGenericSign, KSign).Kind != KGenericSign {
		// `const X: int = 5;` (com tipo): continua sendo uma declaração real
		if our {
			exportPlainConst(file, data, name)
		}
		return
	}

	if escapeAhead(file) {
		return // `const x := \@import(...)`: fica para a próxima passada
	}

	if n := peek(file); n.Kind == KIdentifier && n.Lex == "@import" {
		file.Next()
		ConstImport(file, name, data, our)
		return
	}

	ConstExpr(file, name, data, our)
}

// ---------------------------------------------------------------- @define

// Param é um parâmetro de @define. O último pode ser variadico (Spec.Item != nil).
type Param struct {
	Name string
	Spec Spec
}

// Macro é um @define. Func diz se foi declarado com parênteses colados no nome.
//
// Over guarda os overloads: outros @define F(...) com o mesmo nome e parâmetros
// diferentes. Só a cabeça do conjunto (o que está em Macros) tem Over; o
// conjunto nunca é alterado depois de guardado (ver addOverload).
type Macro struct {
	Name   string
	Func   bool
	Params []Param
	Body   []Token
	Over   []*Macro
}

func specEqual(a, b Spec) bool {
	if a.Kind != b.Kind || a.Tuple != b.Tuple || len(a.Elems) != len(b.Elems) || (a.Item == nil) != (b.Item == nil) {
		return false
	}
	for i := range a.Elems {
		if !specEqual(a.Elems[i], b.Elems[i]) {
			return false
		}
	}
	return a.Item == nil || specEqual(*a.Item, *b.Item)
}

// sameParams diz se dois @define têm a mesma assinatura (os nomes dos
// parâmetros não contam, só a quantidade e os tipos).
func sameParams(a, b *Macro) bool {
	if len(a.Params) != len(b.Params) {
		return false
	}
	for i := range a.Params {
		if !specEqual(a.Params[i].Spec, b.Params[i].Spec) {
			return false
		}
	}
	return true
}

func hasOverload(set, m *Macro) bool {
	return sameParams(set, m) || slices.ContainsFunc(set.Over, func(o *Macro) bool { return sameParams(o, m) })
}

// addOverload devolve um conjunto novo com m a mais. Copia a cabeça, para não
// mexer no que outros escopos (e os exports `our`) já guardam.
func addOverload(set, m *Macro) *Macro {
	merged := *set
	merged.Over = append(slices.Clone(set.Over), m)
	return &merged
}

// replaceOverload troca, no conjunto, o overload de mesma assinatura que m.
func replaceOverload(set, m *Macro) (*Macro, bool) {
	if sameParams(set, m) {
		r := *m
		r.Over = slices.Clone(set.Over)
		return &r, true
	}

	for i, o := range set.Over {
		if sameParams(o, m) {
			r := *set
			r.Over = slices.Clone(set.Over)
			r.Over[i] = m
			return &r, true
		}
	}
	return nil, false
}

func isVariadic(m *Macro) bool {
	n := len(m.Params)
	return n > 0 && m.Params[n-1].Spec.Item != nil
}

// overloadOrder devolve m e seus overloads na ordem em que são tentados: a
// ordem em que foram declarados, com os variádicos por último (eles casam com
// qualquer quantidade de argumentos).
func overloadOrder(m *Macro) []*Macro {
	all := append([]*Macro{m}, m.Over...)

	rank := func(x *Macro) int {
		if isVariadic(x) {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(all, func(a, b *Macro) int { return rank(a) - rank(b) })
	return all
}

// isLiteralTok diz se t é um literal (string, número, bool, nil).
func isLiteralTok(t Token) bool {
	switch t.Kind {
	case KString, KInteger, KFloat, KBool, KNil:
		return true
	}
	return false
}

// isNornValue: o valor de `@define NOME valor;` precisa ser um único literal
// (com `-` opcional na frente de número) ou começar com `@` (valor norn).
func isNornValue(body []Token) bool {
	switch n := len(body); {
	case n == 0:
		return true
	case strings.HasPrefix(body[0].Lex, "@"):
		return true
	case n == 1:
		return isLiteralTok(body[0])
	case n == 2:
		return body[0].Lex == "-" && (body[1].Kind == KInteger || body[1].Kind == KFloat)
	}
	return false
}

// readDefine lê tudo depois do nome de um @define/@redef (parâmetros e corpo).
// O corpo sem chaves e sem parâmetros (`@define NOME valor;`) só aceita valores norn.
func readDefine(file *CarlaFile, name Token) (*Macro, Token) {
	m := &Macro{Name: name.Lex}

	next := file.Next()
	if next.Lex == "(" && glued(name, next) {
		m.Func = true
		m.Params = parseParams(file, name.Lex)
		next = file.Next()
	}

	var body []Token
	var end Token

	switch {
	case next.Lex == "{":
		body, end = readGroup(file, next)
	case next.Lex == ";":
		end = next
	default:
		file.Back(next)
		body, end = readUntilSemi(file)

		if !m.Func && !isNornValue(body) {
			DefaultOutputs.Fatal(fmt.Errorf("%w (@define %s, got '%s')", errDefineValue, name.Lex, joinTokens(body)))
		}
	}

	m.Body = normalize(body)
	return m, end
}

// PDefine trata:
//
//	@define NOME;                        (vazio)
//	@define NOME valor;                  (valor: um literal ou algo começado em @)
//	@define NOME { qualquer coisa }      (tudo dentro das chaves é a expansão)
//	@define F(a, b: expr, c: |literal, expr|, r: []expr) { ... a ... b ... }
//
// No corpo, o nome do parâmetro é trocado pelo argumento. Também existem
// `p::0` (item de tupla/lista), `p::len`, `a ## b` (cola) e `#p` (vira string).
// Para a expansão ter chaves, escreva-as dentro: @define X { { ... } }.
// Definir um nome que já existe é erro: para trocar o valor use @redef.
//
// Overload: um @define de função pode ser repetido com parâmetros diferentes
// (quantidade ou tipos), e a chamada usa o primeiro que casar, na ordem da
// declaração (os variádicos ficam por último):
//
//	@define log(msg: string)               { print(msg); }
//	@define log(msg: string, level: int)   { print(level, msg); }
//	@define log(first: identifier, r: []expr) { ... }
//
// @redef troca o overload de mesma assinatura; @undef remove todos.
func PDefine(file *CarlaFile, start Token, our bool) {
	name := AssertExpect(file, errDefineName, KIdentifier)
	prev, exists := Macros[name.Lex]

	m, end := readDefine(file, name)

	switch {
	case !exists:
		Macros[m.Name] = m
		if our {
			ourScope().Macros[m.Name] = m
		}

	case !prev.Func || !m.Func:
		fatalf("@define %s: already defined, use @redef to change it (or @undef to remove it); only function-like @defines can be overloaded", name.Lex)

	case hasOverload(prev, m):
		fatalf("@define %s: an overload with these parameters already exists, use @redef to change it", name.Lex)

	default:
		Macros[m.Name] = addOverload(prev, m)

		if our {
			exported := ourScope().Macros
			if cur := exported[m.Name]; cur != nil && cur.Func {
				exported[m.Name] = addOverload(cur, m)
			} else {
				exported[m.Name] = m
			}
		}
	}

	replaceKeep(file, start, span(end, 1), "")
}

// PRedef troca um @define que já existe (mesma sintaxe do @define).
// Se o nome já tinha sido exportado com `our` (ou se é `our @redef`), o export também é trocado.
func PRedef(file *CarlaFile, start Token, our bool) {
	name := AssertExpect(file, errRedefName, KIdentifier)
	prev, exists := Macros[name.Lex]
	if !exists {
		fatalf("@redef %s: it isn't a @define yet, use @define first", name.Lex)
	}

	m, end := readDefine(file, name)

	// com overloads, só o de mesma assinatura é trocado
	merged := m
	if len(prev.Over) > 0 {
		if !m.Func {
			fatalf("@redef %s: it has overloads, it can't become a non-function @define (use @undef first)", name.Lex)
		}

		var ok bool
		if merged, ok = replaceOverload(prev, m); !ok {
			fatalf("@redef %s: no overload has these parameters, use @define to add one", name.Lex)
		}
	}
	Macros[m.Name] = merged

	if exported := ourScope().Macros; our || exported[m.Name] != nil {
		exported[m.Name] = merged
	}

	replaceKeep(file, start, span(end, 1), "")
}

// PUndef trata `@undef NOME;`: remove o @define (e o export `our`). Nome que
// não existe passa em silêncio, como no C; const não pode ser removida.
func PUndef(file *CarlaFile, start Token) {
	name := AssertExpect(file, errUndefName, KIdentifier)
	semi := AssertExpect(file, errSemi, KSemi)

	if _, ok := Macros[name.Lex]; ok {
		delete(Macros, name.Lex)
		delete(ourScope().Macros, name.Lex)
	} else if _, isConst := Defines[name.Lex]; isConst {
		fatalf("@undef %s: it is a const, only @define can be removed", name.Lex)
	}

	replaceKeep(file, start, span(semi, 1), "")
}

func parseParams(file *CarlaFile, macro string) []Param {
	st := newFileStream(file)
	var params []Param

	if st.Peek().Lex == ")" {
		st.Next()
		st.Commit()
		return nil
	}

	for {
		t := st.Next()
		if t.Kind != KIdentifier {
			fatalf("@define %s: expected a parameter name, got '%s'", macro, t.Lex)
		}
		if slices.ContainsFunc(params, func(p Param) bool { return p.Name == t.Lex }) {
			fatalf("@define %s: duplicated parameter '%s'", macro, t.Lex)
		}
		if n := len(params); n > 0 && params[n-1].Spec.Item != nil {
			fatalf("@define %s: the variadic parameter '%s' must be the last one", macro, params[n-1].Name)
		}

		p := Param{Name: t.Lex, Spec: Spec{Kind: "any"}}
		if st.Peek().Lex == ":" {
			st.Next()
			p.Spec = parseSpec(st, false)
		}
		params = append(params, p)

		sep := st.Next()
		if sep.Lex == ")" {
			break
		}
		if sep.Lex != "," {
			fatalf("@define %s: expected ',' or ')' after parameter '%s', got '%s'", macro, p.Name, sep.Lex)
		}
	}

	st.Commit()
	return params
}

// expandMacro tenta expandir m. start é onde a troca começa (o próprio nome, ou
// o namespace em `ns.NOME`). Devolve false (sem mexer em nada) se m é de função
// e o nome não vem seguido de '(' — igual ao C.
func expandMacro(file *CarlaFile, m *Macro, start, name Token) bool {
	if !m.Func {
		bump("@define " + m.Name)
		replaceKeep(file, start, span(name, len(name.Lex)), substitute(m.Body, nil, true))
		return true
	}

	st := newFileStream(file)
	if st.Peek().Lex != "(" {
		st.Abort()
		return false
	}
	st.Next()

	if len(m.Over) > 0 {
		return expandOverload(file, st, m, start)
	}

	args := map[string]Val{}
	stops := map[string]bool{",": true, ")": true}

	for i, p := range m.Params {
		v, ok := matchSpec(st, p.Spec, stops)
		if !ok {
			fatalf("@define %s: argument %d ('%s') doesn't match its type", m.Name, i+1, p.Name)
		}
		args[p.Name] = v

		if p.Spec.Item != nil {
			break
		}

		switch next := st.Peek(); {
		case next.Lex == ",":
			st.Next()
		case next.Lex == ")" && i+1 < len(m.Params) && m.Params[i+1].Spec.Item != nil:
			// o variadico pode ficar vazio
		case i+1 < len(m.Params):
			fatalf("@define %s: expected %d arguments", m.Name, len(m.Params))
		}
	}

	for _, p := range m.Params {
		if _, ok := args[p.Name]; !ok { // variadico vazio depois do último ','
			args[p.Name] = Val{List: true}
		}
	}

	closing := st.Next()
	if closing.Lex != ")" {
		fatalf("@define %s: too many arguments (expected %d)", m.Name, len(m.Params))
	}
	st.Commit()

	bump("@define " + m.Name)
	replaceKeep(file, start, span(closing, 1), substitute(m.Body, args, true))
	return true
}

// matchArgs tenta casar os argumentos de uma chamada (já depois do `(`, até o
// `)` inclusive) com os parâmetros de m. Não dá erro: devolve false se não
// casar, para o próximo overload ser tentado.
func matchArgs(st *fileStream, m *Macro) (map[string]Val, bool) {
	args := map[string]Val{}
	stops := map[string]bool{",": true, ")": true}

	for i, p := range m.Params {
		v, ok := matchSpec(st, p.Spec, stops)
		if !ok {
			return nil, false
		}
		args[p.Name] = v

		if p.Spec.Item != nil {
			break
		}

		switch next := st.Peek(); {
		case next.Lex == ",":
			st.Next()
		case next.Lex == ")" && i+1 < len(m.Params) && m.Params[i+1].Spec.Item != nil:
			// o variadico pode ficar vazio
		case i+1 < len(m.Params):
			return nil, false
		}
	}

	for _, p := range m.Params {
		if _, ok := args[p.Name]; !ok { // variadico vazio depois do último ','
			args[p.Name] = Val{List: true}
		}
	}

	if st.Next().Lex != ")" {
		return nil, false
	}
	return args, true
}

// expandOverload é o expandMacro de um @define com overloads: tenta cada um
// (ver overloadOrder) e expande o primeiro cujos parâmetros casam com os
// argumentos. st já consumiu o `(`.
func expandOverload(file *CarlaFile, st *fileStream, m *Macro, start Token) bool {
	after := st.Mark()

	for _, c := range overloadOrder(m) {
		st.Reset(after)

		args, ok := matchArgs(st, c)
		if !ok {
			continue
		}

		closing, _ := st.Last()
		st.Commit()

		bump("@define " + m.Name)
		replaceKeep(file, start, span(closing, 1), substitute(c.Body, args, true))
		return true
	}

	st.Abort()
	fatalf("@define %s: none of its %d overloads accepts these arguments", m.Name, len(m.Over)+1)
	return false
}

// member resolve `v::N` e `v::len` logo depois de um nome (toks[j:]).
func member(v Val, toks []Token, j int) (string, int) {
	if j+1 < len(toks) && toks[j].Lex == "::" {
		m := toks[j+1].Lex

		if m == "len" {
			return strconv.Itoa(len(v.Items)), 2
		}
		if n, err := strconv.Atoi(m); err == nil {
			if n < 0 || n >= len(v.Items) {
				fatalf("index %d is out of range (%d items)", n, len(v.Items))
			}
			return v.Items[n].String(), 2
		}
	}
	return v.String(), 0
}

// substitute monta o corpo trocando os nomes de env pelos valores.
// bare: nomes soltos (corpo de @define); senão, só `$nome` (corpo de @for/@zip).
func substitute(body []Token, env map[string]Val, bare bool) string {
	var e emitter

	for i := 0; i < len(body); i++ {
		t := body[i]

		switch {
		case t.Lex == "##":
			e.paste = true
			continue

		case !bare && t.Lex == "#" && i+1 < len(body) && isDollarName(body[i+1]) && glued(t, body[i+1]):
			// #$nome  ->  "valor"   (também #$p::0)
			if v, ok := env[body[i+1].Lex[1:]]; ok {
				text, n := member(v, body, i+2)
				e.putSpan(quoteStr(text), t, body[i+1+n])
				i += 1 + n
				continue
			}

		case bare && t.Lex == "#" && i+1 < len(body):
			if v, ok := env[body[i+1].Lex]; ok {
				e.putSpan(`"`+strings.ReplaceAll(v.String(), `"`, `\"`)+`"`, t, body[i+1])
				i++
				continue
			}
		}

		name := ""
		afterDot := i > 0 && body[i-1].Lex == "."

		switch {
		case bare && t.Kind == KIdentifier && !afterDot:
			name = t.Lex
		case !bare && isDollarName(t):
			name = t.Lex[1:]
		}

		if v, ok := env[name]; ok && name != "" {
			text, n := member(v, body, i+1)
			e.putSpan(text, t, body[i+n])
			i += n
			continue
		}

		e.put(t.Lex, t)
	}

	return e.b.String()
}

// ---------------------------------------------------------------- @if

// Operadores de comparação são palavras (eq ne lt le gt ge), assim não
// dependem de como o lexer quebra `==`, `<=` etc.
var cmpOps = map[string]bool{"eq": true, "ne": true, "lt": true, "le": true, "gt": true, "ge": true}

// defineValue devolve o valor de um nome (macro ou const) e se ele existe.
func defineValue(name string) (string, bool) {
	if m, ok := Macros[name]; ok {
		return joinTokens(m.Body), true
	}
	if v, ok := Defines[name]; ok {
		return v, true
	}
	return "", false
}

type operand struct {
	text    string
	ident   bool // veio de um nome
	defined bool // literais sempre existem
}

func (o operand) truthy() bool {
	if o.ident {
		return o.defined
	}
	switch o.text {
	case "true":
		return true
	case "false":
		return false
	}
	fatalf("@if: '%s' isn't a condition (use a name, true/false or a comparison)", o.text)
	return false
}

func cmpInt(a int64, op string, b int64) bool {
	switch op {
	case "eq":
		return a == b
	case "ne":
		return a != b
	case "lt":
		return a < b
	case "le":
		return a <= b
	case "gt":
		return a > b
	}
	return a >= b
}

func compareOperands(a operand, op string, b operand) bool {
	if !a.defined || !b.defined { // nome indefinido é diferente de tudo
		return op == "ne"
	}

	if x, err := strconv.ParseInt(a.text, 0, 64); err == nil {
		if y, err := strconv.ParseInt(b.text, 0, 64); err == nil {
			return cmpInt(x, op, y)
		}
	}

	switch op {
	case "eq":
		return a.text == b.text
	case "ne":
		return a.text != b.text
	}
	fatalf("@if: '%s' only works with integers (got %s and %s)", op, a.text, b.text)
	return false
}

type condParser struct {
	toks []Token
	i    int
}

// fail é o fatalf do parser de condição: mostra a condição inteira que foi lida,
// com os tokens separados por | (para ver exatamente o que o lexer entregou).
func (p *condParser) fail(format string, args ...any) {
	parts := make([]string, len(p.toks))
	for i, t := range p.toks {
		parts[i] = t.Lex
	}
	fatalf(format+" [condition tokens: %s]", append(args, strings.Join(parts, " | "))...)
}

func (p *condParser) more() bool { return p.i < len(p.toks) }

func (p *condParser) peekLex() string {
	if !p.more() {
		return ""
	}
	return p.toks[p.i].Lex
}

func (p *condParser) next() Token {
	if !p.more() {
		p.fail("@if: the condition ended too early")
	}
	t := p.toks[p.i]
	p.i++
	return t
}

func (p *condParser) operand() operand {
	t := p.next()

	switch {
	case t.Lex == "-" && p.more() && (p.toks[p.i].Kind == KInteger || p.toks[p.i].Kind == KFloat):
		return operand{text: "-" + p.next().Lex, defined: true}
	case isLiteralTok(t) || t.Lex == "true" || t.Lex == "false":
		return operand{text: t.Lex, defined: true}
	case strings.HasPrefix(t.Lex, "@"):
		return operand{text: t.Lex, defined: true}
	case t.Kind == KIdentifier:
		v, ok := defineValue(t.Lex)
		return operand{text: v, ident: true, defined: ok}
	}

	p.fail("@if: unexpected '%s' in the condition", t.Lex)
	return operand{}
}

func (p *condParser) unary() bool {
	switch p.peekLex() {
	case "not":
		p.i++
		return !p.unary()
	case "(":
		p.i++
		v := p.or()
		if p.next().Lex != ")" {
			p.fail("@if: expected ')'")
		}
		return v
	}

	left := p.operand()
	op := p.peekLex()
	if !cmpOps[op] {
		return left.truthy()
	}
	p.i++
	return compareOperands(left, op, p.operand())
}

func (p *condParser) and() bool {
	v := p.unary()
	for p.peekLex() == "and" {
		p.i++
		r := p.unary() // sempre lê, para consumir os tokens
		v = v && r
	}
	return v
}

func (p *condParser) or() bool {
	v := p.and()
	for p.peekLex() == "or" {
		p.i++
		r := p.and()
		v = v || r
	}
	return v
}

func evalCond(toks []Token) bool {
	if len(toks) == 0 {
		DefaultOutputs.Fatal(errIfCond)
	}

	p := &condParser{toks: toks}
	v := p.or()
	if p.more() {
		p.fail("@if: unexpected '%s' in the condition", p.peekLex())
	}
	return v
}

// evalCondMsg é o evalCond do @assert: depois da condição aceita, opcionalmente,
// uma vírgula e uma string com a mensagem de erro.
func evalCondMsg(toks []Token) (bool, string) {
	if len(toks) == 0 {
		DefaultOutputs.Fatal(errAssert)
	}

	p := &condParser{toks: toks}
	v := p.or()

	msg := ""
	if p.more() {
		if p.peekLex() == "," {
			p.i++
		}
		if p.i == len(p.toks)-1 && p.toks[p.i].Kind == KString {
			msg = trimQuotes(p.toks[p.i].Lex)
			p.i++
		}
		if p.more() {
			p.fail("@assert: unexpected '%s' after the condition", p.peekLex())
		}
	}
	return v, msg
}

// readCond lê a condição até o `{` que abre o bloco (fora de parênteses).
func readCond(file *CarlaFile, what string) ([]Token, Token) {
	var toks []Token
	for depth := 0; ; {
		t := file.Next()

		switch {
		case t.Kind == KEOF:
			fatalf("%s: missing the { } block", what)
		case t.Lex == "{" && depth == 0:
			return toks, t
		case t.Lex == ";" || t.Lex == "}":
			fatalf("%s: found '%s' before the { block, the condition read so far was '%s'", what, t.Lex, joinTokens(toks))
		case t.Lex == "(":
			depth++
		case t.Lex == ")":
			depth--
		}
		toks = append(toks, t)
	}
}

// PIf trata
//
//	@if COND { ... } @elseif COND { ... } @else { ... }
//
// COND aceita: `NOME` (verdadeiro se NOME está definido), `true`/`false`,
// comparações `NOME eq valor` (eq ne lt le gt ge; inteiros comparam como
// número, o resto como texto, aspas incluídas), `not`, `and`, `or` e `( )`.
// Um operando pode ser literal, `@valor` ou outro nome (vale o valor dele).
// Só o ramo escolhido sobrevive e é reescaneado: @define dentro de ramo
// descartado nunca é registrado, e condições depois do ramo escolhido não
// são avaliadas.
func PIf(file *CarlaFile, start Token) {
	var chosen []Token
	taken := false

	cond, open := readCond(file, "@if")

	var end Token
	for {
		body, closing := readGroup(file, open)
		end = closing

		if !taken && evalCond(cond) {
			chosen, taken = body, true
		}

		next := file.Next()
		if next.Lex == "@elseif" {
			cond, open = readCond(file, "@elseif")
			continue
		}
		if next.Lex == "@else" {
			body, end = readGroup(file, expectLex(file, "{", errIfBlock))
			if !taken {
				chosen = body
			}
			break
		}

		file.Back(next)
		break
	}

	bump("@if")
	replaceKeep(file, start, span(end, 1), joinTokens(chosen))
}

// ---------------------------------------------------------------- @for / @zip

// loopTail lê `sep "..."` (opcional) e o corpo { }, comum a @for e @zip.
func loopTail(file *CarlaFile, what string) (string, []Token, Token) {
	sep := " "
	next := file.Next()
	if next.Lex == "sep" {
		str := AssertExpect(file, fmt.Errorf("%s: 'sep' needs a string.", what), KString)
		sep = strings.NewReplacer(`\n`, "\n", `\t`, "\t", `\"`, `"`, `\\`, `\`).Replace(trimQuotes(str.Lex))
		next = file.Next()
	}
	if next.Lex != "{" {
		fatalf("%s needs a body in { }", what)
	}

	body, end := readGroup(file, next)
	return sep, normalize(body), end
}

// runLoop expande o corpo uma vez por env (com `$_index`) e agenda a troca.
func runLoop(file *CarlaFile, what string, start, end Token, sep string, body []Token, envs []map[string]Val) {
	pieces := make([]string, len(envs))
	for idx, env := range envs {
		env["_index"] = intVal(int64(idx))
		pieces[idx] = substitute(body, env, false)
	}

	bump(what)
	replaceKeep(file, start, span(end, 1), strings.Join(pieces, sep))
}

// PFor trata um for em tempo de compilação:
//
//	@for i in 0..4 { x$i = $i; }              (0..=3 também; range(a, b, passo))
//	@for n in (a, b, c) sep ", " { $n: int }
//	@for |k, v| in (|a, 1|, |b, 2|) { $k = $v; }
//	@define files { (second, third) }
//	@for f in $files { ... }                  ($ força a expansão do @define)
//
// O corpo usa `$nome`. `$_index` é o índice da volta. Sem `sep`, as voltas
// ficam separadas por espaço (em uma linha só, para não deslocar as linhas). O resultado é reescaneado, então vale gerar @define,
// @for e usos de macros.
func PFor(file *CarlaFile, start Token) {
	vars := forVars(file)

	if in := file.Next(); in.Lex != "in" {
		fatalf("@for: expected 'in', got '%s'", in.Lex)
	}
	items := forItems(file)
	sep, body, end := loopTail(file, "@for")

	envs := make([]map[string]Val, len(items))
	for idx, item := range items {
		env := map[string]Val{}

		if len(vars) == 1 {
			env[vars[0]] = item
		} else {
			if !item.Tuple || len(item.Items) != len(vars) {
				fatalf("@for: item %d should be a tuple with %d values", idx, len(vars))
			}
			for k, name := range vars {
				env[name] = item.Items[k]
			}
		}
		envs[idx] = env
	}

	runLoop(file, "@for", start, end, sep, body, envs)
}

func zipVars(file *CarlaFile) []string {
	var vars []string
	for {
		vars = append(vars, AssertExpect(file, nil, KIdentifier).Lex)

		n := file.Next()
		if n.Lex == "in" {
			return vars
		}
		if n.Lex != "," {
			fatalf("@zip: expected ',' or 'in', got '%s'", n.Lex)
		}
	}
}

// PZip itera várias listas ao mesmo tempo, como um @for:
//
//	@zip a, b in (1, 2, 3), (x, y, z) sep ", " { $a: $b }     ->  1: x, 2: y, 3: z
//	@zip i, n in range(3), (aa, bb, cc) { int $n = $i; }
//
// Cada lista aceita a mesma sintaxe do @for (range(...), (a, b, c), a..b, a..=b),
// uma por nome, e todas precisam ter o mesmo tamanho. Um item tupla pode ser
// aberto com `$a::0`, e `$_index` é o índice da volta.
func PZip(file *CarlaFile, start Token) {
	vars := zipVars(file)

	var lists [][]Val
	for {
		lists = append(lists, forItems(file))

		next := file.Next()
		if next.Lex != "," {
			file.Back(next)
			break
		}
	}

	if len(lists) != len(vars) {
		fatalf("@zip: %d names but %d lists", len(vars), len(lists))
	}
	size := len(lists[0])
	for i, l := range lists {
		if len(l) != size {
			fatalf("@zip: list %d has %d items, but list 1 has %d", i+1, len(l), size)
		}
	}

	sep, body, end := loopTail(file, "@zip")

	envs := make([]map[string]Val, size)
	for idx := range envs {
		env := map[string]Val{}
		for k, name := range vars {
			env[name] = lists[k][idx]
		}
		envs[idx] = env
	}

	runLoop(file, "@zip", start, end, sep, body, envs)
}

func forVars(file *CarlaFile) []string {
	t := file.Next()
	if t.Lex != "|" {
		if t.Kind != KIdentifier {
			fatalf("@for: expected a name or |a, b|, got '%s'", t.Lex)
		}
		return []string{t.Lex}
	}

	var vars []string
	for {
		vars = append(vars, AssertExpect(file, nil, KIdentifier).Lex)

		n := file.Next()
		if n.Lex == "|" {
			return vars
		}
		if n.Lex != "," {
			fatalf("@for: expected ',' or '|', got '%s'", n.Lex)
		}
	}
}

func toVal(part []Token) Val {
	if len(part) == 1 && part[0].Lex == "||" {
		return Val{Tuple: true}
	}

	if n := len(part); n >= 2 && part[0].Lex == "|" && part[n-1].Lex == "|" {
		v := Val{Tuple: true}
		for _, p := range splitTop(part[1 : n-1]) {
			v.Items = append(v.Items, Val{Toks: p})
		}
		return v
	}
	return Val{Toks: part}
}

func intVal(n int64) Val {
	return Val{Toks: []Token{{Lex: strconv.FormatInt(n, 10), Kind: KInteger}}}
}

func parseInt(s string) int64 {
	n, err := strconv.ParseInt(s, 0, 64)
	if err != nil {
		fatalf("@for: '%s' isn't an integer", s)
	}
	return n
}

func intRange(from, to, step int64) []Val {
	if step == 0 {
		fatalf("@for: the step can't be 0")
	}

	var out []Val
	for i := from; step > 0 && i < to || step < 0 && i > to; i += step {
		if len(out) >= maxLoopSize {
			fatalf("@for: more than %d iterations", maxLoopSize)
		}
		out = append(out, intVal(i))
	}
	return out
}

// tokenSrc é uma fonte de tokens com devolução: o arquivo ou o corpo de um @define.
type tokenSrc struct {
	next func() Token
	back func(Token)
}

func fromFile(file *CarlaFile) tokenSrc {
	return tokenSrc{
		next: func() Token { return file.Next() },
		back: func(t Token) { file.Back(t) },
	}
}

func fromTokens(toks []Token) tokenSrc {
	i := 0
	return tokenSrc{
		next: func() Token {
			if i >= len(toks) {
				return Token{Kind: KEOF}
			}
			i++
			return toks[i-1]
		},
		back: func(t Token) {
			if t.Kind != KEOF {
				i--
			}
		},
	}
}

// dollarName reconhece `$nome` começando em t (um token só, ou `$` colado em
// um identificador). Se não for, não consome nada além de t.
func dollarName(src tokenSrc, t Token) (string, bool) {
	if isDollarName(t) {
		return t.Lex[1:], true
	}

	if t.Lex == "$" {
		n := src.next()
		if n.Kind == KIdentifier && glued(t, n) {
			return n.Lex, true
		}
		src.back(n)
	}
	return "", false
}

// defineTokens devolve o corpo de um @define usado como valor (`$nome`).
// Só vale para @define sem parâmetros: função e const não são valores.
func defineTokens(name string) []Token {
	m, ok := Macros[name]

	switch {
	case !ok:
		if _, isConst := Defines[name]; isConst {
			fatalf("@for: '$%s' is a const, only a @define can be used as a value", name)
		}
		fatalf("@for: '$%s' isn't a @define", name)
	case m.Func:
		fatalf("@for: '$%s' is a function-like @define, it can't be used as a value", name)
	}
	return m.Body
}

// expandDollars troca cada `$nome` pelo corpo do @define (nos argumentos do range).
func expandDollars(toks []Token) []Token {
	var out []Token
	for _, t := range normalize(toks) {
		if isDollarName(t) {
			out = append(out, defineTokens(t.Lex[1:])...)
			continue
		}
		out = append(out, t)
	}
	return out
}

// forInt lê um inteiro, literal ou `$nome` (um @define cujo corpo é o número).
func forInt(src tokenSrc) int64 {
	t := src.next()

	if name, ok := dollarName(src, t); ok {
		return parseInt(joinTokens(defineTokens(name)))
	}
	if t.Kind != KInteger {
		fatalf("@for: expected an integer, got '%s'", t.Lex)
	}
	return parseInt(t.Lex)
}

func forItems(file *CarlaFile) []Val {
	return forItemsSrc(fromFile(file), 0)
}

// forItemsSrc lê a lista de um @for/@zip: range(...), (a, b, c), a..b, a..=b
// ou `$nome`, um @define sem parâmetros cujo corpo é uma dessas formas:
//
//	@define files { (second, third) }
//	@for f in $files { ... }
//
// O `$` força a expansão: sem ele, `files` seria só um identificador.
func forItemsSrc(src tokenSrc, depth int) []Val {
	t := src.next()

	if name, ok := dollarName(src, t); ok {
		if depth >= 16 {
			fatalf("@for: '$%s': @defines nested too deep, is something recursive?", name)
		}
		bump("@for $" + name)

		body := fromTokens(defineTokens(name))
		items := forItemsSrc(body, depth+1)

		if extra := body.next(); extra.Kind != KEOF {
			fatalf("@for: '$%s' should hold only a list, a range or a..b (found '%s' after it)", name, extra.Lex)
		}
		return items
	}

	switch {
	case t.Lex == "range":
		open := src.next()
		if open.Lex != "(" {
			fatalf("@for: range needs parentheses")
		}

		args, _ := readGroupFn(src.next, open)
		parts := splitTop(expandDollars(args))

		n := make([]int64, len(parts))
		for i, p := range parts {
			n[i] = parseInt(joinTokens(p))
		}

		switch len(n) {
		case 1:
			return intRange(0, n[0], 1)
		case 2:
			return intRange(n[0], n[1], 1)
		case 3:
			return intRange(n[0], n[1], n[2])
		}
		fatalf("@for: range takes 1 to 3 arguments")

	case t.Lex == "(":
		group, _ := readGroupFn(src.next, t)

		var items []Val
		for _, p := range splitTop(normalize(group)) {
			items = append(items, toVal(p))
		}
		return items

	case t.Kind == KInteger:
		// o `..` pode vir como um token só ou como pontos separados
		op := ""
		for {
			n := src.next()
			if n.Kind == KEOF || !strings.HasPrefix("..=", op+n.Lex) {
				src.back(n)
				break
			}
			op += n.Lex
		}
		if op != ".." && op != "..=" {
			fatalf("@for: expected '..' or '..=' after '%s'", t.Lex)
		}

		to := forInt(src)
		if op == "..=" {
			to++
		}
		return intRange(parseInt(t.Lex), to, 1)
	}

	fatalf("@for: expected range(...), a list in parentheses, a..b or a $define after 'in', got '%s'", t.Lex)
	return nil
}

// ---------------------------------------------------------------- @match

const (
	pLit = iota
	pBind
	pGroup
)

type pnode struct {
	kind  int
	lit   string
	name  string
	spec  Spec
	sub   []pnode
	rep   string // nome da repetição (nome..$( ... ))
	sep   string
	quant byte // 0, '?', '*' ou '+'
}

// MatchRule é um `@match { padrão } { modelo }`.
type MatchRule struct {
	Anchor string
	Nodes  []pnode // o padrão, sem o token âncora
	Names  map[string]bool
	Tmpl   []Token
}

type RepVal struct {
	Items []map[string]Val
	Sep   string
}

type Env struct {
	Binds map[string]Val
	Reps  map[string]*RepVal
	cur   map[string]map[string]Val
}

// PMatch trata
//
//	@match {
//	  fn n:$identifier(a..$(b:$identifier : c:$type),*) $(-> r:$type)? B:$block
//	} {
//	  $r $n = fn(..$($a::c $a::b)) $B
//	}
//
// Padrão: o primeiro token é a âncora (literal). `nome:$tipo` captura um
// fragmento (identifier, literal, string, int, token, tt, block, type, expr, any).
// `rep..$( ... )` captura uma repetição, com separador e quantidade
// opcionais depois, como no Rust: `),*`  `)+`  `);*`  `)?`. `$( ... )?` é um
// trecho opcional (os nomes de dentro ficam vazios se ele não aparecer).
// Modelo: `$nome` põe a captura; `..$( ... )` repete para cada item da
// repetição referenciada por `$rep::campo`, usando o separador do padrão.
// `...$( ... )` repete sem separador (as voltas ficam só separadas por
// espaço), e `#$rep::campo` vira a string do campo. Exemplo, um `use` que
// importa todos os arquivos:
//
//	@match {
//	  use files..$(f:$identifier),+ ;
//	} {
//	  ...$( ..@import("./" #$files::f ".crl"); )
//	}
//
// Sempre que o padrão casa em qualquer lugar do código, ele é trocado pelo modelo.
func PMatch(file *CarlaFile, start Token) {
	pat, _ := readGroup(file, expectLex(file, "{", errMatch))
	tmpl, end := readGroup(file, expectLex(file, "{", errMatch))

	if n := file.Next(); n.Lex == ";" {
		end = n
	} else {
		file.Back(n)
	}

	rule := &MatchRule{Names: map[string]bool{}, Tmpl: normalize(tmpl)}
	nodes := compilePattern(normalize(pat), rule.Names)

	if len(nodes) == 0 || nodes[0].kind != pLit {
		fatalf("@match: the pattern must start with a literal token (the anchor)")
	}
	rule.Anchor, rule.Nodes = nodes[0].lit, nodes[1:]

	Matches[rule.Anchor] = append(Matches[rule.Anchor], rule)
	replaceKeep(file, start, span(end, 1), "")
}

func isQuant(s string) bool { return s == "*" || s == "+" || s == "?" }

// compileGroup compila o `(` ... `)` que começa em toks[open] e o que vem logo depois (sep/quant).
func compileGroup(toks []Token, open int, names map[string]bool) (pnode, int) {
	end := -1
	for j, depth := open, 0; j < len(toks) && end < 0; j++ {
		switch toks[j].Lex {
		case "(":
			depth++
		case ")":
			if depth--; depth == 0 {
				end = j
			}
		}
	}
	if end < 0 {
		fatalf("@match: unbalanced '$('")
	}

	node := pnode{kind: pGroup, sub: compilePattern(toks[open+1:end], names)}

	j := end + 1
	switch {
	case j < len(toks) && isQuant(toks[j].Lex):
		node.quant = toks[j].Lex[0]
		j++
	case j+1 < len(toks) && isQuant(toks[j+1].Lex) && !isClose(toks[j].Lex):
		node.sep, node.quant = toks[j].Lex, toks[j+1].Lex[0]
		j += 2
	}
	return node, j
}

func compilePattern(toks []Token, names map[string]bool) []pnode {
	var nodes []pnode

	for i := 0; i < len(toks); i++ {
		t := toks[i]

		switch {
		case t.Kind == KIdentifier && i+3 < len(toks) &&
			toks[i+1].Lex == ".." && toks[i+2].Lex == "$" && toks[i+3].Lex == "(":
			node, next := compileGroup(toks, i+3, map[string]bool{})
			node.rep = t.Lex
			if node.quant == 0 {
				node.quant = '*'
			}
			nodes = append(nodes, node)
			i = next - 1

		case t.Lex == "$" && i+1 < len(toks) && toks[i+1].Lex == "(":
			node, next := compileGroup(toks, i+1, names)
			if node.quant == 0 {
				fatalf("@match: a $( ... ) group needs ?, * or + after it")
			}
			nodes = append(nodes, node)
			i = next - 1

		case t.Kind == KIdentifier && i+2 < len(toks) && toks[i+1].Lex == ":" && isDollarName(toks[i+2]):
			kind := toks[i+2].Lex[1:]
			if !kinds[kind] {
				fatalf("@match: unknown fragment type '$%s'", kind)
			}
			names[t.Lex] = true
			nodes = append(nodes, pnode{kind: pBind, name: t.Lex, spec: Spec{Kind: kind}})
			i += 2

		default:
			nodes = append(nodes, pnode{kind: pLit, lit: t.Lex})
		}
	}
	return nodes
}

// matchLit aceita o literal mesmo que o lexer o tenha quebrado em vários tokens.
func matchLit(s *fileStream, lit string) bool {
	acc := ""
	for len(acc) < len(lit) {
		t := s.Next()
		if t.Kind == KEOF {
			return false
		}

		if acc += t.Lex; !strings.HasPrefix(lit, acc) {
			return false
		}
	}
	return true
}

func followOf(nodes []pnode, i int, outer string) string {
	if i+1 < len(nodes) {
		if nodes[i+1].kind == pLit {
			return nodes[i+1].lit
		}
		return ""
	}
	return outer
}

func matchNodes(s *fileStream, nodes []pnode, binds map[string]Val, reps map[string]*RepVal, outer string) bool {
	for i, n := range nodes {
		follow := followOf(nodes, i, outer)

		switch n.kind {
		case pLit:
			if !matchLit(s, n.lit) {
				return false
			}

		case pBind:
			var stops map[string]bool
			if follow != "" {
				stops = map[string]bool{follow: true}
			}

			v, ok := matchSpec(s, n.spec, stops)
			if !ok {
				return false
			}
			binds[n.name] = v

		case pGroup:
			if !matchGroup(s, n, binds, reps, follow) {
				return false
			}
		}
	}
	return true
}

func matchGroup(s *fileStream, n pnode, binds map[string]Val, reps map[string]*RepVal, follow string) bool {
	inner := follow
	if n.sep != "" {
		inner = n.sep
	}

	var items []map[string]Val
	committed := s.Mark()

	for {
		start := s.Mark()
		item := map[string]Val{}

		if !matchNodes(s, n.sub, item, map[string]*RepVal{}, inner) || s.Mark() == start {
			s.Reset(committed)
			break
		}

		items = append(items, item)
		committed = s.Mark()

		if n.quant == '?' {
			break
		}
		if n.sep != "" {
			if s.Peek().Lex != n.sep {
				break
			}
			s.Next()
		}
	}

	if n.quant == '+' && len(items) == 0 {
		return false
	}

	switch {
	case n.rep != "":
		reps[n.rep] = &RepVal{Items: items, Sep: n.sep}
	case n.quant == '?' && len(items) == 1:
		for k, v := range items[0] {
			binds[k] = v
		}
	}
	return true
}

// tryMatches testa as regras ancoradas em data. Se alguma casa, agenda a troca.
func tryMatches(file *CarlaFile, data Token) bool {
	for _, rule := range Matches[data.Lex] {
		st := newFileStream(file)

		// saída antecipada: se o padrão continua com um literal que já não
		// bate com o próximo token, nem monta o Env (é o que matchLit faria)
		if len(rule.Nodes) > 0 && rule.Nodes[0].kind == pLit {
			if t := st.Peek(); !strings.HasPrefix(rule.Nodes[0].lit, t.Lex) {
				st.Abort()
				continue
			}
		}

		env := &Env{
			Binds: map[string]Val{},
			Reps:  map[string]*RepVal{},
			cur:   map[string]map[string]Val{},
		}

		if !matchNodes(st, rule.Nodes, env.Binds, env.Reps, "") {
			st.Abort()
			continue
		}

		end := span(data, len(data.Lex))
		if last, ok := st.Last(); ok {
			end = span(last, len(last.Lex))
		}
		st.Commit()

		bump("@match " + rule.Anchor)

		var e emitter
		renderTemplate(&e, rule, rule.Tmpl, env)
		replaceKeep(file, data, end, e.b.String())
		return true
	}
	return false
}

func closeIndex(toks []Token, open int) int {
	for j, depth := open, 0; j < len(toks); j++ {
		switch toks[j].Lex {
		case "(":
			depth++
		case ")":
			if depth--; depth == 0 {
				return j
			}
		}
	}
	fatalf("@match: unbalanced '(' in the template")
	return len(toks)
}

func repName(toks []Token) string {
	for i := 0; i+1 < len(toks); i++ {
		if isDollarName(toks[i]) && toks[i+1].Lex == "::" {
			return toks[i].Lex[1:]
		}
	}
	fatalf("@match: ..$( ... ) in the template needs a $rep::field inside")
	return ""
}

func renderTemplate(e *emitter, rule *MatchRule, toks []Token, env *Env) {
	for i := 0; i < len(toks); i++ {
		t := toks[i]

		switch {
		case (t.Lex == ".." || t.Lex == "...") && i+2 < len(toks) && toks[i+1].Lex == "$" && toks[i+2].Lex == "(":
			end := closeIndex(toks, i+2)
			inner := toks[i+3 : end]

			name := repName(inner)
			rep := env.Reps[name]
			if rep == nil {
				fatalf("@match: '%s' isn't a repetition of the pattern", name)
			}

			for k, item := range rep.Items {
				if k > 0 {
					if t.Lex == ".." {
						e.tight(rep.Sep)
					} else {
						e.tight("") // `...`: sem separador, só força o espaço
					}
				}
				env.cur[name] = item
				renderTemplate(e, rule, inner, env)
			}
			delete(env.cur, name)
			i = end

		case t.Lex == "#" && i+1 < len(toks) && isDollarName(toks[i+1]) && glued(t, toks[i+1]):
			// #$nome  ->  "valor"   (também #$rep::campo, dentro de ..$( ... ))
			name := toks[i+1].Lex[1:]

			if i+3 < len(toks) && toks[i+2].Lex == "::" {
				if item, ok := env.cur[name]; ok {
					v, ok := item[toks[i+3].Lex]
					if !ok {
						fatalf("@match: repetition '%s' has no field '%s'", name, toks[i+3].Lex)
					}

					e.putSpan(quoteStr(v.String()), t, toks[i+3])
					i += 3
					continue
				}
			}

			v, ok := env.Binds[name]
			if !ok && !rule.Names[name] {
				fatalf("@match: the template uses $%s, which the pattern doesn't capture", name)
			}

			e.putSpan(quoteStr(v.String()), t, toks[i+1])
			i++

		case isDollarName(t):
			name := t.Lex[1:]

			if i+2 < len(toks) && toks[i+1].Lex == "::" {
				item, ok := env.cur[name]
				if !ok {
					fatalf("@match: $%s::%s used outside of ..$( ... )", name, toks[i+2].Lex)
				}

				v, ok := item[toks[i+2].Lex]
				if !ok {
					fatalf("@match: repetition '%s' has no field '%s'", name, toks[i+2].Lex)
				}

				e.putSpan(v.String(), t, toks[i+2])
				i += 2
				continue
			}

			v, ok := env.Binds[name]
			if !ok && !rule.Names[name] {
				fatalf("@match: the template uses $%s, which the pattern doesn't capture", name)
			}
			e.put(v.String(), t) // opcional que não apareceu fica vazio

		default:
			e.put(t.Lex, t)
		}
	}
}

// ---------------------------------------------------------------- demais builtins

// POur trata `our const ...`, `our @define ...` e `our @redef ...`. Devolve
// false se o `our` não vem antes disso (nesse caso ele passa intacto, como um
// identificador comum).
func POur(file *CarlaFile, our Token) bool {
	next := peek(file)

	switch {
	case next.Kind == KConst:
		file.Next()
		PConst(file, our, true)
	case next.Lex == "@define":
		file.Next()
		PDefine(file, our, true)
	case next.Lex == "@redef":
		file.Next()
		PRedef(file, our, true)
	case next.Kind == KDettach:
		file.Next()
		PDettach(file, our, true)
	default:
		return false
	}
	return true
}

// PDettach trata `..@import("lib");` e `our ..@import("lib");` (nesse caso data
// é o `our`, que some junto, e quem importar este arquivo também enxerga lib).
func PDettach(file *CarlaFile, data Token, our bool) {
	if escapeAhead(file) {
		return // `..\@import(...)`: o Runner tira a barra, a próxima passada importa
	}

	id := expectValue(file)
	if id.Kind != KIdentifier || id.Lex != "@import" {
		return
	}

	str := parenString(file, errImport)
	semi := AssertExpect(file, errSemi, KSemi)

	DettachImport(file, str.Lex, data, semi, our)
}

func PStart(file *CarlaFile, data Token) {
	replace(file, data, peek(file), "..@import(\"entry\");\n")
}

func PNullptr(file *CarlaFile, data Token) {
	replace(file, data, peek(file), "\"\" as generic_ptr")
}

// PUncert trata `@uncert(<expressão>)` -> `| <expressão>, error |`.
// A expressão inteira entra (a.b.c, chamadas, outras tuplas...) e, como o
// resultado é reescaneado, macros dentro dela também são expandidas.
func PUncert(file *CarlaFile, data Token) {
	open := AssertExpect(file, errUncert, KLeftParen)
	toks, closing := readGroup(file, open)

	if len(toks) == 0 {
		fatalf("@uncert needs an expression between the parentheses")
	}

	replaceKeep(file, data, span(closing, 1), "| "+joinTokens(toks)+", error |")
}

// PNamespaceMember resolve, para libs importadas, `ns.const`, `ns.a.b.const` e
// `ns.MACRO(...)` (só o que a lib marcou com `our`). Aqui data é o uuid: o
// define do namespace já trocou `ns` por ele.
func PNamespaceMember(file *CarlaFile, data Token) {
	ns := nsLibs[data.Lex]

	for ns != nil {
		dot := file.Next()
		if dot.Lex != "." {
			file.Back(dot)
			return
		}

		name := AssertExpect(file, nil, KIdentifier)
		if target, found := ns.Defines[name.Lex]; found {
			// `io.strings` (um `our const strings := @import(...)` da lib io): o
			// id de `strings` precisa ser conhecido aqui para `io.strings.f` valer
			if head, _, _ := strings.Cut(target, "."); libByID[head] != nil {
				nsLibs[head] = libByID[head]
			}
			replace(file, data, span(name, len(name.Lex)), target)
			return
		}
		if m, found := ns.Macros[name.Lex]; found {
			expandMacro(file, m, data, name)
			return
		}
		if ns.Consts[name.Lex] {
			// o const continua declarado no código (a lib entra inline), então
			// `ns.X` vira só `X`, como `ns.f` das funções
			replace(file, data, span(name, len(name.Lex)), name.Lex)
			return
		}

		if target, found := ns.All[name.Lex]; found {
			// const da lib que não foi marcado com `our`: a expressão é colada igual
			replace(file, data, span(name, len(name.Lex)), target)
			return
		}

		ns = ns.Sub[name.Lex] // desce: lib.routines.CRoutineDefault...
	}
}

// ---------------------------------------------------------------- funções: @export e namespaces

// Uma função é declarada como `tipo id = fn(tipo a, tipo b) { ... }`. O Norn
// conhece os ids das funções de cada arquivo e controla quem pode usá-los:
//
//   - import com namespace: o id só pode ser usado como `ns.id` (vira `id`), e
//     só se o arquivo exportou o id. `id` solto, fora do arquivo, é erro;
//   - import sem namespace (`..@import`): só os ids exportados podem ser
//     usados fora do arquivo;
//   - o import não vaza: se `stdio` faz `..@import("strings")`, quem importa
//     `stdio` não enxerga as funções nem os tipos de `strings` (`string`...).
//     Precisa importar `strings` também. Para `stdio` repassar `strings` a quem
//     o importa, use `our ..@import("strings");` (e então `io.f` também vale
//     para as funções de `strings`);
//   - dentro do próprio arquivo tudo vale.
//
// Quem decide é o passo final (finalizeFunctions), que roda depois de todas as
// macros terem sido expandidas e por isso enxerga o código real.

var (
	fnLibs     = map[string]*FnLib{}   // arquivos com funções, por caminho
	fnOwners   = map[string][]string{} // id de função -> caminhos que o definem
	scopedLibs = map[string]bool{}     // libs já resolvidas (e conferidas) em escopo próprio
)

// recordImport anota que o arquivo importer importou imported diretamente.
func recordImport(importer, imported string) {
	if importer == "" || importer == imported {
		return
	}
	if fnImports[importer] == nil {
		fnImports[importer] = map[string]bool{}
	}
	fnImports[importer][imported] = true
}

// recordReexport anota `our ..@import("x")` em importer: quem importar importer
// também enxerga x.
func recordReexport(importer, imported string) {
	if importer == "" || importer == imported {
		return
	}
	if fnReexports[importer] == nil {
		fnReexports[importer] = map[string]bool{}
	}
	fnReexports[importer][imported] = true
}

// reexports diz se file reexporta lib (direta ou indiretamente, por `our ..@import`).
func reexports(file, lib string, seen map[string]bool) bool {
	if seen[file] {
		return false
	}
	seen[file] = true

	for r := range fnReexports[file] {
		if r == lib || reexports(r, lib, seen) {
			return true
		}
	}
	return false
}

// sees diz se o arquivo from enxerga os símbolos de lib: importou lib
// diretamente, ou importou um arquivo que a reexporta com `our`.
func sees(from, lib string) bool {
	for imp := range fnImports[from] {
		if imp == lib || reexports(imp, lib, map[string]bool{}) {
			return true
		}
	}
	return false
}

// findFn acha, em path ou nos arquivos que ele reexporta, a lib que declara a função name.
func findFn(path, name string, seen map[string]bool) *FnLib {
	if seen[path] {
		return nil
	}
	seen[path] = true

	if lib := fnLibs[path]; lib != nil && lib.IDs[name] {
		return lib
	}
	for r := range fnReexports[path] {
		if lib := findFn(r, name, seen); lib != nil {
			return lib
		}
	}
	return nil
}

// findType acha, em path ou nos arquivos que ele reexporta, a lib que declara o tipo name.
func findType(path, name string, seen map[string]bool) *FnLib {
	if seen[path] {
		return nil
	}
	seen[path] = true

	if lib := fnLibs[path]; lib != nil && lib.Types[name] {
		return lib
	}
	for r := range fnReexports[path] {
		if lib := findType(r, name, seen); lib != nil {
			return lib
		}
	}
	return nil
}

// exportStmt é um @export: `*` (all), `* except { ... }` (all + names) ou `{ ... }` (names).
type exportStmt struct {
	all   bool
	names map[string]bool
}

// FnLib guarda as funções de um arquivo e o que ele exporta.
type FnLib struct {
	Path       string
	IDs        map[string]bool
	Types      map[string]bool // tipos declarados no arquivo (nível de cima)
	Stmts      []exportStmt
	Namespaced bool     // importada com namespace em algum lugar
	Aliases    []string // os namespaces, para a mensagem de erro
	Open       bool     // arquivo principal: nada é restrito
}

func getFnLib(path string) *FnLib {
	lib := fnLibs[path]
	if lib == nil {
		lib = &FnLib{Path: path, IDs: map[string]bool{}, Types: map[string]bool{}}
		fnLibs[path] = lib
	}
	return lib
}

// exposed diz se algum @export libera id. Em `all`, names são as exceções.
func (l *FnLib) exposed(id string) bool {
	for _, s := range l.Stmts {
		if s.all != s.names[id] { // all && !exceção, ou lista && listado
			return true
		}
	}
	return false
}

// PExport trata
//
//	@export *
//	@export { a, b, c }
//	@export * except { a, b, c }
//
// (o ';' no fim é opcional). Ela vira `@_exported "all|list|except nomes..."`,
// uma marca inerte que o passo final lê (lá se sabe de qual arquivo é) e remove.
// Assim um @export dentro de @if/@for só vale se o ramo for escolhido.
func PExport(file *CarlaFile, start Token) {
	t := file.Next()
	kind, end := "", t
	var names []string

	switch t.Lex {
	case "*":
		kind = "all"
		if n := peek(file); n.Lex == "except" {
			file.Next()
			kind = "except"
			names, end = exportNames(file, expectLex(file, "{", errExport))
		}
	case "{":
		kind = "list"
		names, end = exportNames(file, t)
	default:
		DefaultOutputs.Fatal(errExport)
	}

	if n := peek(file); n.Lex == ";" {
		end = file.Next()
	}

	code := `@_exported "` + strings.Join(append([]string{kind}, names...), " ") + `"`
	replaceKeep(file, start, span(end, 1), code)
}

// exportNames lê `a, b, c }` (open já foi consumido) e devolve os nomes e o `}`.
func exportNames(file *CarlaFile, open Token) ([]string, Token) {
	toks, closing := readGroup(file, open)

	var names []string
	for i, t := range toks {
		if i%2 == 1 {
			if t.Lex != "," {
				DefaultOutputs.Fatal(errExport)
			}
			continue
		}
		if t.Kind != KIdentifier || t.Lex == "*" || strings.HasPrefix(t.Lex, "@") {
			DefaultOutputs.Fatal(errExport)
		}
		names = append(names, t.Lex)
	}
	return names, closing
}

func parseExported(quoted string) exportStmt {
	fields := strings.Fields(trimQuotes(quoted))

	st := exportStmt{all: fields[0] != "list", names: map[string]bool{}}
	for _, name := range fields[1:] {
		st.names[name] = true
	}
	return st
}

// ftok é um token do passo final (que não depende do lexer do Carla).
type ftok struct {
	s          string
	kind       byte // 'i' identificador, 's' string, 'n' número, 'p' pontuação
	start, end int
}

// maskComments troca comentários (`--`, `//` e `/* */`) por espaços, sem
// mexer no tamanho nem nas quebras de linha, para o texto dentro deles não
// contar como uso de função.
func maskComments(text string) []byte {
	b := []byte(text)
	n := len(b)

	for i := 0; i < n; i++ {
		switch {
		case b[i] == '"':
			for i++; i < n && b[i] != '"'; i++ {
				if b[i] == '\\' {
					i++
				}
			}

		case b[i] == '-' && i+1 < n && b[i+1] == '-',
			b[i] == '/' && i+1 < n && b[i+1] == '/':
			for ; i < n && b[i] != '\n'; i++ {
				b[i] = ' '
			}

		case b[i] == '/' && i+1 < n && b[i+1] == '*':
			b[i], b[i+1] = ' ', ' '
			for i += 2; i < n && !(b[i] == '*' && i+1 < n && b[i+1] == '/'); i++ {
				if b[i] != '\n' {
					b[i] = ' '
				}
			}
			if i+1 < n {
				b[i], b[i+1] = ' ', ' '
				i++
			}
		}
	}
	return b
}

func scanFnTokens(src []byte) []ftok {
	var toks []ftok
	n := len(src)

	for i := 0; i < n; {
		c := src[i]

		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			i++

		case c == '"':
			j := i + 1
			for j < n && src[j] != '"' {
				if src[j] == '\\' {
					j++
				}
				j++
			}
			j = min(j+1, n)

			toks = append(toks, ftok{string(src[i:j]), 's', i, j})
			i = j

		case c == '@' || wordByte(c):
			j := i + 1
			for j < n && (src[j] == '@' || wordByte(src[j])) {
				j++
			}

			kind := byte('i')
			if c >= '0' && c <= '9' {
				kind = 'n'
			}

			toks = append(toks, ftok{string(src[i:j]), kind, i, j})
			i = j

		default:
			toks = append(toks, ftok{string(src[i : i+1]), 'p', i, i + 1})
			i++
		}
	}
	return toks
}

// pathStack acompanha, pelos marcadores @pushfile/@popfile, de qual arquivo é o código.
type pathStack struct{ paths []string }

func (s *pathStack) push(p string) { s.paths = append(s.paths, p) }
func (s *pathStack) top() string   { return s.paths[len(s.paths)-1] }
func (s *pathStack) has(p string) bool {
	return slices.Contains(s.paths, p)
}

func (s *pathStack) pop() {
	if len(s.paths) > 1 {
		s.paths = s.paths[:len(s.paths)-1]
	}
}

// inScoped diz se estamos dentro de uma lib importada com namespace: ela já foi
// conferida inteira no escopo dela, e o `ns.f` que virou `f` lá não pode ser
// conferido de novo como uso solto.
func (s *pathStack) inScoped() bool {
	for _, p := range s.paths[1:] {
		if scopedLibs[p] {
			return true
		}
	}
	return false
}

// trackFile reconhece `@pushfile "p"` e `@popfile` em toks[i]. Devolve o índice
// do último token do marcador e se era um marcador.
func trackFile(toks []ftok, i int, st *pathStack) (int, bool) {
	switch toks[i].s {
	case "@pushfile":
		if i+1 < len(toks) && toks[i+1].kind == 's' && len(toks[i+1].s) >= 2 {
			st.push(trimQuotes(toks[i+1].s))
			return i + 1, true
		}
		return i, true
	case "@popfile":
		st.pop()
		return i, true
	}
	return i, false
}

// fnDefAt reconhece `id = fn (` com toks[i] sendo o `fn`.
func fnDefAt(toks []ftok, i int) (string, bool) {
	if i < 2 || i+1 >= len(toks) || toks[i].kind != 'i' || toks[i].s != "fn" {
		return "", false
	}
	if toks[i-1].s != "=" || toks[i-2].kind != 'i' || toks[i+1].s != "(" {
		return "", false
	}
	return toks[i-2].s, true
}

const (
	unfoldKeyword = "unfold" // começa cada forward reference gerada
	unfoldsFile   = "unfolds" // arquivo falso (@pushfile) que embrulha todas elas
)

// joinFtoks junta tokens do passo final: colados continuam colados, o resto
// (espaço, quebra de linha, comentário) vira um espaço só.
func joinFtoks(toks []ftok) string {
	var b strings.Builder
	for k, t := range toks {
		if k > 0 && t.start != toks[k-1].end {
			b.WriteByte(' ')
		}
		b.WriteString(t.s)
	}
	return b.String()
}

// declStart acha onde começa a declaração da função: o primeiro token depois
// do fim da anterior (`;`, `{`, `}`) ou de um marcador (@pushfile, @popfile,
// @_exported, @addlines). id é o índice do nome da função.
func declStart(toks []ftok, id int) int {
	j := id - 1

	for ; j >= 0; j-- {
		t := toks[j]

		switch {
		case t.s == ";" || t.s == "{" || t.s == "}" || t.s == "@popfile":
			return j + 1
		case t.kind == 's' && j > 0 && (toks[j-1].s == "@pushfile" || toks[j-1].s == "@_exported"):
			return j + 1
		case t.kind == 'n' && j > 0 && (toks[j-1].s == "@addlines" ||
			(toks[j-1].s == "-" && j > 1 && toks[j-2].s == "@addlines")):
			return j + 1
		}
	}
	return j + 1
}

// typeKeywords são as palavras que declaram um tipo: o identificador logo
// depois delas (`using Nome = ...;`, `struct Nome { }`...) é um tipo do arquivo.
// Se o Carla ganhar outra forma de declarar tipo, é só acrescentar aqui.
var typeKeywords = map[string]bool{"using": true, "struct": true, "enum": true, "union": true}

// typeDeclAt reconhece uma declaração de tipo em toks[i] e devolve o nome dele.
func typeDeclAt(toks []ftok, i int) (string, bool) {
	if !typeKeywords[toks[i].s] || i+1 >= len(toks) || toks[i+1].kind != 'i' {
		return "", false
	}
	if toks[i].s == "using" && (i+2 >= len(toks) || toks[i+2].s != "=") {
		return "", false // `using ns;` não declara tipo
	}
	return toks[i+1].s, true
}

// opensExtend diz se o `{` em toks[i] abre um `extend a.b { ... }`.
func opensExtend(toks []ftok, i int) bool {
	for j := i - 1; j >= 0; j-- {
		switch toks[j].s {
		case ";", "{", "}":
			return false
		case "extend":
			return true
		}
	}
	return false
}

// topLevelEnds devolve, para cada token, o byte onde termina a declaração de
// nível de cima que o contém: o `;` fora de { }, ou o `}` que fecha o bloco
// (junto com o `;` colado depois dele, se houver). É onde dá para inserir
// código sem partir uma declaração ao meio. size é o tamanho do texto.
func topLevelEnds(toks []ftok, size int) []int {
	ends := make([]int, len(toks))
	start, depth := 0, 0

	for i, t := range toks {
		done := false

		switch t.s {
		case "{":
			depth++
		case "}":
			depth--
			done = depth <= 0 && !(i+1 < len(toks) && toks[i+1].s == ";")
		case ";":
			done = depth <= 0
		}
		if !done {
			continue
		}

		for k := start; k <= i; k++ {
			ends[k] = t.end
		}
		start, depth = i+1, 0
	}

	for k := start; k < len(toks); k++ {
		ends[k] = size
	}
	return ends
}

// forward é uma forward reference e o byte do texto onde ela entra (0 = topo).
type forward struct {
	pos  int
	decl string
}

// forwardDecl monta `unfold TIPO id = fn(params);` a partir da definição
// `TIPO id = fn(params) ...` (toks[i] é o `fn`): o tipo de retorno é tudo o que
// vem antes do nome, na mesma declaração. Devolve também onde ela deve entrar:
// logo depois da declaração do último tipo do arquivo (typeEnd) que a
// assinatura usa, ou 0 (o topo) se ela só usa tipos que o arquivo não declara
// (os primitivos); `[]dyn` conta como um uso de `string`. Devolve false se for só uma declaração (`fn(...);`, que já
// é uma forward reference) ou se faltar o `)`.
func forwardDecl(toks []ftok, i int, id string, typeEnd map[string]int) (string, int, bool) {
	end := -1
	for j, depth := i+1, 0; j < len(toks) && end < 0; j++ {
		switch toks[j].s {
		case "(":
			depth++
		case ")":
			if depth--; depth == 0 {
				end = j
			}
		}
	}

	if end < 0 || (end+1 < len(toks) && toks[end+1].s == ";") {
		return "", 0, false
	}

	from := declStart(toks, i-2)
	typ := toks[from : i-2]

	pos := 0
	needs := func(name string) {
		if e, found := typeEnd[name]; found && e > pos {
			pos = e
		}
	}

	for _, part := range [][]ftok{typ, toks[i : end+1]} {
		for k, t := range part {
			if t.kind != 'i' {
				continue
			}
			needs(t.s)

			// caso especial: `[]dyn` depende de `string`
			if t.s == "dyn" && k >= 2 && part[k-1].s == "]" && part[k-2].s == "[" {
				needs("string")
			}
		}
	}

	head := unfoldKeyword
	if text := joinFtoks(typ); text != "" {
		head += " " + text
	}
	return head + " " + id + " = " + joinFtoks(toks[i:end+1]) + ";\n", pos, true
}

// finalizeFunctions é o passo final de um arquivo já totalmente expandido
// (base é o caminho dele; root, se é o arquivo principal):
//
//  1. registra as funções de cada arquivo e lê (e remove) os @export;
//  2. troca `ns.f` por `f`, conferindo que f foi exportada;
//  3. recusa o uso solto de função de outro arquivo: sempre, se a lib foi
//     importada com namespace; se não foi exportada, nos imports sem namespace;
//  4. no arquivo principal, copia a assinatura de cada função do nível de
//     cima (fora de qualquer { }) como forward reference. Ela vai para o
//     topo ou, se a assinatura usa tipos declarados no arquivo, logo depois
//     da declaração do último deles:
//
//     @pushfile "unfolds"
//     unfold void a = fn();
//     @popfile
//
//     O bloco é um arquivo falso: este passo ignora tudo o que está dentro dele.
func finalizeFunctions(content []byte, base string, root bool) []byte {
	text := string(content)
	toks := scanFnTokens(maskComments(text))

	if root {
		getFnLib(base).Open = true
	}

	type edit struct {
		start, end int
		repl       string
	}
	var edits []edit

	type check struct {
		lib   *FnLib
		names map[string]bool
	}
	var checks []check

	// 1) funções e @export
	st := &pathStack{paths: []string{base}}
	depth, plain := 0, 0
	var blocks []bool // para cada { aberto: é um `extend`?

	var ends []int // onde termina a declaração de nível de cima de cada token
	if root {
		ends = topLevelEnds(toks, len(text))
	}
	typeEnd := map[string]int{} // tipo -> byte onde termina a declaração dele

	var forwards []forward
	seen := map[string]bool{}

	for i := 0; i < len(toks); i++ {
		if j, ok := trackFile(toks, i, st); ok {
			i = j
			continue
		}

		if st.top() == unfoldsFile {
			continue // forward references: completamente ignoradas
		}

		t := toks[i]
		if t.kind == 'p' {
			switch t.s {
			case "{":
				ext := opensExtend(toks, i)
				blocks = append(blocks, ext)
				if !ext {
					plain++
				}
				depth++
			case "}":
				if n := len(blocks); n > 0 {
					if !blocks[n-1] {
						plain--
					}
					blocks = blocks[:n-1]
				}
				depth--
			}
		}
		if t.kind != 'i' {
			continue
		}

		// tipos do nível de cima (e filhos de `extend`, que ficam no fim dele)
		if name, ok := typeDeclAt(toks, i); ok {
			if plain == 0 {
				lib := getFnLib(st.top())
				lib.Types[name] = true

				if !slices.Contains(typeOwners[name], lib.Path) {
					typeOwners[name] = append(typeOwners[name], lib.Path)
				}
			}
			if root && plain == 0 {
				typeEnd[name] = ends[i]
			}
		}

		if t.s == "@_exported" && i+1 < len(toks) && toks[i+1].kind == 's' {
			stmt := parseExported(toks[i+1].s)
			lib := getFnLib(st.top())

			lib.Stmts = append(lib.Stmts, stmt)
			checks = append(checks, check{lib, stmt.names})
			edits = append(edits, edit{t.start, toks[i+1].end, ""})

			i++
			continue
		}

		if id, ok := fnDefAt(toks, i); ok {
			lib := getFnLib(st.top())
			lib.IDs[id] = true

			if !slices.Contains(fnOwners[id], lib.Path) {
				fnOwners[id] = append(fnOwners[id], lib.Path)
			}

			if root && depth == 0 {
				if decl, pos, ok := forwardDecl(toks, i, id, typeEnd); ok && !seen[decl] {
					seen[decl] = true
					forwards = append(forwards, forward{pos, decl})
				}
			}
		}
	}

	for _, c := range checks {
		for name := range c.names {
			if !c.lib.IDs[name] {
				fatalf("@export: '%s' isn't a function declared in %s", name, c.lib.Path)
			}
		}
	}

	// 2) e 3) namespaces e uso solto
	st = &pathStack{paths: []string{base}}
	for i := 0; i < len(toks); i++ {
		if j, ok := trackFile(toks, i, st); ok {
			i = j
			continue
		}

		if st.top() == unfoldsFile {
			continue
		}

		t := toks[i]
		if t.kind != 'i' {
			continue
		}

		member := i > 0 && toks[i-1].s == "." && !(i > 1 && toks[i-2].s == ".")

		// `"texto"::f(...)`, `T::f(...)`: o `::` chega aqui como dois `:` colados.
		// Só é membro (ignorado) quando é uma chamada; `::f` sem `(` é uso
		// comum: segue as regras de namespace/export.
		if i > 1 && toks[i-1].s == ":" && toks[i-2].s == ":" && toks[i-1].start == toks[i-2].end {
			member = i+1 < len(toks) && toks[i+1].s == "("
		}

		// ns.f  (o Norn já trocou `ns` pelo id interno da lib)
		if mod := nsLibs[t.s]; mod != nil && !member &&
			i+2 < len(toks) && toks[i+1].s == "." && toks[i+2].kind == 'i' {

			name := toks[i+2].s

			if lib := findFn(mod.Path, name, map[string]bool{}); lib != nil {
				if !st.has(lib.Path) && !lib.exposed(name) {
					fatalf("'%s' isn't exported by '%s' (add it to an @export)", name, libName(lib.Path))
				}

				edits = append(edits, edit{t.start, toks[i+2].end, name})
				i += 2
			} else if findType(mod.Path, name, map[string]bool{}) != nil {
				// `ns.Tipo` -> `Tipo` (tipos não passam pelo @export)
				edits = append(edits, edit{t.start, toks[i+2].end, name})
				i += 2
			}
			continue
		}

		if member || st.inScoped() {
			continue
		}

		owners := append(slices.Clone(fnOwners[t.s]), typeOwners[t.s]...)
		if len(owners) == 0 || slices.ContainsFunc(owners, st.has) {
			continue // não é função de arquivo nenhum, ou é do arquivo em que estamos
		}

		cur := st.top()
		for _, p := range owners {
			lib := fnLibs[p]

			kind := "function"
			if !lib.IDs[t.s] {
				kind = "type"
			}

			switch {
			case lib.Open:
			case lib.Namespaced:
				uses := make([]string, len(lib.Aliases))
				for k, a := range lib.Aliases {
					uses[k] = a + "." + t.s
				}
				fatalf("%s '%s' belongs to the lib '%s' and can only be used through a namespace (%s)",
					kind, t.s, libName(p), strings.Join(uses, ", "))
			case lib.IDs[t.s] && !lib.exposed(t.s):
				fatalf("function '%s' of '%s' isn't exported (add it to an @export)", t.s, libName(p))
			case !sees(cur, p):
				var by []string
				for importer, set := range fnImports {
					if set[p] {
						by = append(by, libName(importer))
					}
				}
				slices.Sort(by)
				fatalf("%s '%s' belongs to '%s', which '%s' doesn't import (it was imported by: %s): import it explicitly, or make the importer reexport it with `our ..@import(...)`",
					kind, t.s, libName(p), libName(cur), strings.Join(by, ", "))
			}
		}
	}

	// 4) forward references: no topo (só tipos primitivos) ou logo depois da
	//    declaração do último tipo que usam; cada grupo no arquivo falso
	groups := map[int][]string{}
	var positions []int
	for _, f := range forwards {
		if _, ok := groups[f.pos]; !ok {
			positions = append(positions, f.pos)
		}
		groups[f.pos] = append(groups[f.pos], f.decl)
	}

	for _, pos := range positions {
		block := pushFile(unfoldsFile) + strings.Join(groups[pos], "") + popFile
		if pos > 0 {
			block = " " + block
		}
		edits = append(edits, edit{pos, pos, block})
	}

	if len(edits) == 0 {
		return content
	}

	// uma inserção (start == end) vem antes de uma troca que começa no mesmo ponto
	slices.SortStableFunc(edits, func(a, b edit) int {
		if a.start != b.start {
			return a.start - b.start
		}
		return (a.end - a.start) - (b.end - b.start)
	})

	var out strings.Builder
	last := 0
	for _, e := range edits {
		out.WriteString(text[last:e.start])
		out.WriteString(e.repl)
		last = e.end
	}
	out.WriteString(text[last:])

	return []byte(out.String())
}

// ---------------------------------------------------------------- driver

// quoteStr escreve s como um literal de string (uma linha só, com escapes).
func quoteStr(s string) string {
	var b strings.Builder

	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')

	return b.String()
}

// PAssert trata `@assert CONDIÇÃO;` e `@assert CONDIÇÃO "mensagem";`. A
// condição tem a mesma sintaxe do @if. Se for falsa a compilação para; se for
// verdadeira a linha some.
//
// Atenção: strings vizinhas são juntadas antes (ver mergeStrings), então se a
// condição terminar em uma string, separe a mensagem com vírgula:
// `@assert X eq "a", "mensagem";`.
func PAssert(file *CarlaFile, start Token) {
	toks, semi := readUntilSemi(file)

	ok, msg := evalCondMsg(toks)
	if !ok {
		if msg == "" {
			msg = joinTokens(toks)
		}
		fatalf("@assert failed: %s", msg)
	}

	replaceKeep(file, start, span(semi, 1), "")
}

// PEmbed trata `@embed("./arquivo")`: vira o conteúdo do arquivo como um
// literal de string. O caminho é relativo à pasta do arquivo principal, como
// nos imports.
func PEmbed(file *CarlaFile, start Token) {
	AssertExpect(file, errEmbed, KLeftParen)
	str := AssertExpect(file, errEmbed, KString)
	closing := AssertExpect(file, errEmbed, KRightParen)

	name := trimQuotes(str.Lex)
	if !strings.HasPrefix(name, "./") {
		fatalf("@embed needs a path starting with './' (got %s)", str.Lex)
	}

	path := ValidatePath(name)

	data, err := os.ReadFile(path)
	if err != nil {
		fatalf("@embed: can't read %s: %v", path, err)
	}

	replaceKeep(file, start, span(closing, 1), quoteStr(string(data)))
}

// isPaste diz se data é o primeiro `#` de um `##`.
func isPaste(file *CarlaFile, data Token) bool {
	if data.Lex != "#" {
		return false
	}

	next := peek(file)
	return next.Lex == "#" && next.Line == data.Line && glued(data, next)
}

// PPaste trata `a ## b` solto no código: cola os dois lados, `ab`. As duas
// pontas precisam ser identificador ou número, e são expandidas antes (se `a`
// é um @define, vale o valor dele). Dentro de @define, @for, @zip e @match o
// `##` também funciona: lá ele cola os pedaços da expansão.
func PPaste(file *CarlaFile, data, prev Token) {
	file.Next() // o segundo '#'
	next := peek(file)

	pasteable := func(t Token) bool {
		return (t.Kind == KIdentifier || t.Kind == KInteger) && t.Lex != "" && wordByte(t.Lex[0])
	}

	if !pasteable(prev) || !pasteable(next) {
		fatalf("## needs an identifier or a number on each side (got '%s' and '%s')", prev.Lex, next.Lex)
	}

	replaceKeep(file, span(prev, len(prev.Lex)), next, "")
}

// isEscape diz se data é uma `\` colada em uma diretiva (`\@import`, `\@if`...).
func isEscape(file *CarlaFile, data Token) bool {
	if data.Lex != `\` {
		return false
	}

	next := peek(file)
	return next.Line == data.Line && glued(data, next) && strings.HasPrefix(next.Lex, "@")
}

// escapeAhead diz se os próximos dois tokens são `\@diretiva`, sem consumi-los.
// Serve para as diretivas que leem o token seguinte antes de a barra chegar ao Runner.
func escapeAhead(file *CarlaFile) bool {
	a := file.Next()
	if a.Lex != `\` {
		file.Back(a)
		return false
	}

	b := file.Next()
	file.Back(b)
	file.Back(a)

	return b.Line == a.Line && glued(a, b) && strings.HasPrefix(b.Lex, "@")
}

// isMember diz se o token atual é o nome logo depois de um `.` ou de um `::`
// (`a.f`, `"texto"::f(...)`): esse nome pertence ao que está antes dele, então
// nunca é trocado por um define/macro/const nem tratado como `ns.nome`. O
// lexer pode entregar o `::` como um token só ou como dois `:` colados.
//
// Com `::` isso só vale quando é uma chamada (`::abc(`). Sem `(` (`::abc`) o
// nome é um identificador comum: é expandido e segue as regras de namespace.
// Com `.` vale sempre, chamada ou não.
func isMember(file *CarlaFile, prev, prev2 Token) bool {
	switch prev.Lex {
	case ".":
		return true
	case "::":
		return peek(file).Lex == "("
	case ":":
		return prev2.Lex == ":" && glued(prev2, prev) && peek(file).Lex == "("
	}
	return false
}

func dispatchIdentifier(file *CarlaFile, data, prev Token, member bool) {
	switch data.Lex {
	case "our":
		if POur(file, data) {
			return
		}
	case "@define":
		PDefine(file, data, false)
		return
	case "@redef":
		PRedef(file, data, false)
		return
	case "@undef":
		PUndef(file, data)
		return
	case "@export":
		PExport(file, data)
		return
	case "@assert":
		PAssert(file, data)
		return
	case "@embed":
		PEmbed(file, data)
		return
	case "@if":
		PIf(file, data)
		return
	case "@else", "@elseif":
		fatalf("%s without a matching @if", data.Lex)
		return
	case "@match":
		PMatch(file, data)
		return
	case "@for":
		PFor(file, data)
		return
	case "@zip":
		PZip(file, data)
		return
	}

	if !member && !slices.Contains(noDefineAfter, prev.Lex) {
		if target, ok := Defines[data.Lex]; ok {
			replace(file, data, span(data, len(data.Lex)), target)
			return
		}
		if m, ok := Macros[data.Lex]; ok && expandMacro(file, m, data, data) {
			return
		}
	}

	if !member {
		PNamespaceMember(file, data)
	}
}

// ---------------------------------------------------------------- resolução em passada única (gap buffer)

// pathNode é um nó da pilha imutável de arquivos (@pushfile/@popfile): copiar
// o estado do Runner é O(1).
type pathNode struct {
	path   string
	parent *pathNode
}

// scanState é tudo o que o ResolveFile carrega de um token para o outro.
type scanState struct {
	pos         posT
	line        lineT
	ns          nsTracker
	files       *pathNode
	prev, prev2 Token
}

type gapBuf struct {
	file     *CarlaFile
	gapStart uint64
	gapEnd   uint64
}

// commit move os bytes já resolvidos [gapEnd, safePos) para o prefixo de saída [0, gapStart).
func (g *gapBuf) commit(safePos uint64) {
	if safePos <= g.gapEnd {
		return
	}
	n := safePos - g.gapEnd
	if g.gapStart != g.gapEnd {
		copy(g.file.Content[g.gapStart:], g.file.Content[g.gapEnd:safePos])
	}
	g.gapStart += n
	g.gapEnd = safePos
	g.file.GapStart, g.file.GapEnd = g.gapStart, g.gapEnd
}

// splice substitui o trecho [startOff, endOff) (com startOff >= gapEnd) por code,
// usando o espaço livre do gap sem reescrever o restante do arquivo.
func (g *gapBuf) splice(startOff, endOff uint64, code string) int64 {
	oldGapEnd := g.gapEnd
	prefixLen := startOff - oldGapEnd
	needed := prefixLen + uint64(len(code))

	if endOff >= needed && endOff-needed >= g.gapStart {
		newGapEnd := endOff - needed
		if prefixLen > 0 && newGapEnd != oldGapEnd {
			copy(g.file.Content[newGapEnd:], g.file.Content[oldGapEnd:startOff])
		}
		if len(code) > 0 {
			copy(g.file.Content[newGapEnd+prefixLen:], code)
		}
		g.gapEnd = newGapEnd
		g.file.GapEnd = newGapEnd
		return int64(newGapEnd) - int64(oldGapEnd)
	}

	newGap := max(needed*2, uint64(4096))
	remLen := g.file.Length - endOff
	newBuf := make([]byte, g.gapStart+newGap+needed+remLen)
	copy(newBuf, g.file.Content[:g.gapStart])
	newGapEnd := g.gapStart + newGap
	if prefixLen > 0 {
		copy(newBuf[newGapEnd:], g.file.Content[oldGapEnd:startOff])
	}
	if len(code) > 0 {
		copy(newBuf[newGapEnd+prefixLen:], code)
	}
	if remLen > 0 {
		copy(newBuf[newGapEnd+needed:], g.file.Content[endOff:g.file.Length])
	}
	g.file.Content = newBuf
	g.file.Length = uint64(len(newBuf))
	g.gapEnd = newGapEnd
	g.file.GapEnd = newGapEnd
	return int64(newGapEnd) - int64(oldGapEnd)
}

func mergeCodeStrings(code string) string {
	if strings.Count(code, `"`) <= 2 && strings.Count(code, `'`) <= 2 {
		return code
	}
	tmp := CarlaFile{
		Length:  uint64(len(code)),
		Content: []byte(code),
	}
	mergeStrings(&tmp, Token{})
	if len(tmp.Slice) == 0 {
		return code
	}
	return string(ReplaceAll(tmp.Content, tmp.Slice))
}

// mergeAdjacentString tenta juntar first com strings vizinhas logo adiante em file.
func mergeAdjacentString(file *CarlaFile, first Token) bool {
	q := quoteOf(first)
	if q == 0 {
		return false
	}

	var body strings.Builder
	body.WriteString(trimQuotes(first.Lex))
	last, merged := first, false

	for {
		a := file.Next()
		if quoteOf(a) == q {
			body.WriteString(trimQuotes(a.Lex))
			last, merged = a, true
			continue
		}
		if a.Lex == `\` {
			b := file.Next()
			if quoteOf(b) == q {
				body.WriteString(`\n`)
				body.WriteString(trimQuotes(b.Lex))
				last, merged = b, true
				continue
			}
			file.Back(b)
		}
		file.Back(a)
		break
	}

	if merged {
		bump("string concat")
		replaceKeep(file, first, span(last, len(last.Lex)), string(q)+body.String()+string(q))
	}
	return merged
}

// quoteOf devolve o caractere de aspas de um literal de string (ou 0 se t não for um).
func quoteOf(t Token) byte {
	if t.Kind != KString || len(t.Lex) < 2 {
		return 0
	}
	if q := t.Lex[0]; (q == '"' || q == '\'') && t.Lex[len(t.Lex)-1] == q {
		return q
	}
	return 0
}

// mergeStrings agenda a junção de literais de string vizinhos, como no C:
//
//	"aaaa" "bbb"      ->  "aaaabbb"
//	"aaaa" \ "bbb"    ->  "aaaa\nbbb"     (a `\` entre elas vira uma quebra de linha)
//
// Vale para qualquer string do código (argumentos de @import/@embed, itens de
// @for/@zip, @assert, etc.), com qualquer espaço ou quebra de linha no meio.
// Só junta strings com as mesmas aspas. Os `@pushfile "path"` internos não são
// tocados.
func mergeStrings(file *CarlaFile, prev Token) {
	for {
		first := file.Next()
		if first.Kind == KEOF {
			return
		}

		q := quoteOf(first)
		if q == 0 || prev.Lex == "@pushfile" {
			prev = first
			continue
		}

		var body strings.Builder
		body.WriteString(trimQuotes(first.Lex))

		last, merged := first, false

		for {
			a := file.Next()

			// "a" "b"
			if quoteOf(a) == q {
				body.WriteString(trimQuotes(a.Lex))
				last, merged = a, true
				continue
			}

			// "a" \ "b"
			if a.Lex == `\` {
				b := file.Next()
				if quoteOf(b) == q {
					body.WriteString(`\n`)
					body.WriteString(trimQuotes(b.Lex))
					last, merged = b, true
					continue
				}
				file.Back(b)
			}

			file.Back(a)
			break
		}

		if merged {
			bump("string concat")
			replaceKeep(file, first, span(last, len(last.Lex)), string(q)+body.String()+string(q))
		}
		prev = last
	}
}

// ResolveFile resolve macros, diretivas e concatenação de strings em passada
// única usando um gap buffer: cada expansão é inserida localmente no ponto do
// cursor e resolvida imediatamente antes de avançar para o resto do arquivo.
func ResolveFile(file *CarlaFile) []byte {
	mergeStrings(file, Token{})
	if len(file.Slice) > 0 {
		file.Content = ReplaceAll(file.Content, file.Slice)
		file.Slice = nil
	}

	file.Position, file.Line = 0, 0
	file.Length = uint64(len(file.Content))
	file.GapStart, file.GapEnd = 0, 0
	file.back = nil

	gb := gapBuf{file: file}
	var (
		ns          nsTracker
		files       = &pathNode{path: resolveBase}
		prev, prev2 Token
		prevSnap    = scanState{pos: 0, line: 0, files: files}
		inRun       bool
		runSnap     scanState
	)

	for {
		pos, line := file.Position, file.Line
		if n := len(file.back); n > 0 {
			top := file.back[n-1]
			pos, line = top.Offset, top.Line
		}
		cur := scanState{
			pos: pos, line: line,
			ns: ns, files: files, prev: prev, prev2: prev2,
		}

		safePos := prevSnap.pos
		if inRun {
			safePos = runSnap.pos
		}
		gb.commit(safePos)

		data := file.Next()
		if data.Kind == KEOF {
			gb.commit(file.Length)
			return file.Content[:gb.gapStart]
		}

		curFile = files.path
		switch data.Lex {
		case "@pushfile":
			if n := peek(file); n.Kind == KString {
				files = &pathNode{path: trimQuotes(n.Lex), parent: files}
			}
		case "@popfile":
			if files.parent != nil {
				files = files.parent
			}
		}

		curNS = ns.current()
		ns.feed(data)

		isEsc := isEscape(file, data)
		isPst := !isEsc && isPaste(file, data)

		switch {
		case isEsc:
			replace(file, data, span(data, 1), "")
		case isPst:
			PPaste(file, data, prev)
		default:
			member := isMember(file, prev, prev2)
			if member || len(Matches[data.Lex]) == 0 || !tryMatches(file, data) {
				switch data.Kind {
				case KConst:
					PConst(file, data, false)
				case KStart:
					PStart(file, data)
				case KUncert:
					PUncert(file, data)
				case KNullptr:
					PNullptr(file, data)
				case KDettach:
					PDettach(file, data, false)
				case KIdentifier:
					dispatchIdentifier(file, data, prev, member)
				}
			}
			if len(file.Slice) == 0 && quoteOf(data) != 0 && prev.Lex != "@pushfile" {
				mergeAdjacentString(file, data)
			}
		}

		if len(file.Slice) > 0 {
			snap := cur
			if inRun {
				snap = runSnap
			} else if isEsc || isPst {
				snap = prevSnap
			}

			for i := len(file.Slice) - 1; i >= 0; i-- {
				r := file.Slice[i]
				code := mergeCodeStrings(r.Code)
				shift := gb.splice(r.Start.Offset, r.End.Offset, code)
				snap.pos = uint64(int64(snap.pos) + shift)
			}
			file.Slice = nil

			file.Position, file.Line = snap.pos, snap.line
			file.back = nil
			ns, files = snap.ns, snap.files
			prev, prev2 = snap.prev, snap.prev2
			prevSnap = snap
			inRun = false
			continue
		}

		if (quoteOf(data) != 0 && prev.Lex != "@pushfile") || (data.Lex == `\` && inRun) {
			if !inRun {
				inRun, runSnap = true, cur
			}
		} else {
			inRun = false
		}

		prevSnap = cur
		prev2, prev = prev, data
	}
}

func ResolveText(path, text string) []byte {
	return resolveScoped(path, text, newExports(""))
}

func Parser(info *Info) []byte {
	Ginfo = info
	Defines = map[string]string{}
	Macros = map[string]*Macro{}
	Matches = map[string][]*MatchRule{}
	nsLibs = map[string]*Exports{}
	ourExports, curNS = newExports(""), nil
	libCache = map[string]*Exports{}
	alreadyDidImport = map[string]bool{}
	usedIDs = map[string]bool{}
	expansions = 0
	fnLibs = map[string]*FnLib{}
	fnOwners = map[string][]string{}
	scopedLibs = map[string]bool{}
	fnImports = map[string]map[string]bool{}
	fnReexports = map[string]map[string]bool{}
	typeOwners = map[string][]string{}
	libByID = map[string]*Exports{}
	curFile, resolveBase = info.Main, info.Main

	file := NewCarlaFile(info.Main)
	return finalizeFunctions(ResolveFile(&file), info.Main, true)
}
