package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

var (
	// O que vale no arquivo que está sendo processado (ver session.go).
	Macros  = map[string]*Macro{}
	Matches = map[string][]*MatchRule{} // regras de @match, por token âncora

	expansions int

	// Tokens depois dos quais um identificador nunca é trocado por um macro.
	noDefineAfter = []string{"using", "ns_using", "const", "."}

	errSemi        = errors.New(semicolonError)
	errUncert      = parenErr("uncert")
	errDefineName  = errors.New("@define needs an identifier as its name.")
	errMatch       = errors.New("@match needs two blocks: @match { pattern } { template }")
	errEmbed       = errors.New(`@embed is a builtin that needs a path in parentheses: @embed("./file")`)
	errAssert      = errors.New("@assert needs a condition: @assert COND \"message\";")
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

func expectLex(file *CarlaFile, lex string, err error) Token {
	t := file.Next()
	if t.Lex != lex {
		DefaultOutputs.Fatal(err)
	}
	return t
}

func bump(what string) {
	if expansions++; expansions > maxExpansions {
		fatalf("%s: expansion limit (%d) exceeded, is something recursive?", what, maxExpansions)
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

// ---------------------------------------------------------------- paths

// ValidatePath acha um arquivo relativo (`./...`) à pasta do arquivo atual.
func ValidatePath(filename string) string {
	relative := filepath.Join(filepath.Dir(scope.path), filename)

	path, err := filepath.Abs(relative)
	if err != nil {
		fatalf("%s isn't a valid file path", filename)
	}
	if _, err := os.Stat(path); err != nil {
		fatalf("%s isn't a existent file : %s", relative, path)
	}
	return path
}

func pushFile(path string) string { return "@pushfile \"" + path + "\"\n" }

const popFile = "@popfile\n"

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
// declaração (os variádicos ficam por último).
//
// @redef troca o overload de mesma assinatura; @undef remove todos.
func PDefine(file *CarlaFile, start Token, our bool) {
	name := AssertExpect(file, errDefineName, KIdentifier)
	prev, exists := Macros[name.Lex]

	// o macro que veio de quem importou este arquivo não impede ele de ter o dele
	if scope.inherited[name.Lex] {
		delete(scope.inherited, name.Lex)
		exists = false
	}

	m, end := readDefine(file, name)

	switch {
	case !exists:
		Macros[m.Name] = m
		if our {
			scope.our.macros[m.Name] = m
		}

	case !prev.Func || !m.Func:
		fatalf("@define %s: already defined, use @redef to change it (or @undef to remove it); only function-like @defines can be overloaded", name.Lex)

	case hasOverload(prev, m):
		fatalf("@define %s: an overload with these parameters already exists, use @redef to change it", name.Lex)

	default:
		Macros[m.Name] = addOverload(prev, m)

		if our {
			exported := scope.our.macros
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
	delete(scope.inherited, m.Name)

	if exported := scope.our.macros; our || exported[m.Name] != nil {
		exported[m.Name] = merged
	}

	replaceKeep(file, start, span(end, 1), "")
}

// PUndef trata `@undef NOME;`: remove o @define (e o export `our`). Nome que
// não existe passa em silêncio, como no C.
func PUndef(file *CarlaFile, start Token) {
	name := AssertExpect(file, errUndefName, KIdentifier)
	semi := AssertExpect(file, errSemi, KSemi)

	delete(Macros, name.Lex)
	delete(scope.our.macros, name.Lex)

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

// expandMacro tenta expandir m. start é onde a troca começa. Devolve false
// (sem mexer em nada) se m é de função e o nome não vem seguido de '(' — igual ao C.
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

// defineValue devolve o valor de um macro e se ele existe.
func defineValue(name string) (string, bool) {
	if m, ok := Macros[name]; ok {
		return joinTokens(m.Body), true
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
// Só o ramo escolhido sobrevive e é reescaneado.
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
// Só vale para @define sem parâmetros: função não é um valor.
func defineTokens(name string) []Token {
	m, ok := Macros[name]

	switch {
	case !ok:
		fatalf("@for: '$%s' isn't a @define (a const is Carla's, it can't be used here)", name)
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
// ou `$nome`, um @define sem parâmetros cujo corpo é uma dessas formas.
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

// PMatch trata `@match { padrão } { modelo }`. Sempre que o padrão casa em
// qualquer lugar do código, ele é trocado pelo modelo.
func PMatch(file *CarlaFile, start Token, our bool) {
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

	addRule(Matches, rule)
	if our {
		addRule(scope.our.matches, rule)
	}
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

// POur trata `our @define ...`, `our @redef ...` e `our @match ...`. Devolve
// false se o `our` não vem antes disso: nesse caso ele passa intacto, porque
// `our const` e `our ..@import` são do Carla.
func POur(file *CarlaFile, our Token) bool {
	next := peek(file)

	switch {
	case next.Lex == "@define":
		file.Next()
		PDefine(file, our, true)
	case next.Lex == "@redef":
		file.Next()
		PRedef(file, our, true)
	case next.Lex == "@match":
		file.Next()
		PMatch(file, our, true)
	default:
		return false
	}
	return true
}

func PNullptr(file *CarlaFile, data Token) {
	replace(file, data, peek(file), ".(nil as generic_ptr)")
}

// PUncert trata `@uncert(<expressão>)` -> `| <expressão>, error |`.
func PUncert(file *CarlaFile, data Token) {
	open := AssertExpect(file, errUncert, KLeftParen)
	toks, closing := readGroup(file, open)

	if len(toks) == 0 {
		fatalf("@uncert needs an expression between the parentheses")
	}

	replaceKeep(file, data, span(closing, 1), "| "+joinTokens(toks)+", error |")
}

// ---------------------------------------------------------------- forward references

// ftok é um token do passo final (que não depende do lexer do Carla).
type ftok struct {
	s          string
	kind       byte // 'i' identificador, 's' string, 'n' número, 'p' pontuação
	start, end int
}

// startsComment diz se o `--` em b[i] começa um comentário, e não é o decremento de um valor:
//
//	x--;   a[i]-- }   x --;        decremento: grudado no valor, ou antes do fim da expressão
//	a; -- nota    X(a) -- nota     comentário
//
// É a regra do scan do Carla (src/compiler/modules.rs): as duas mudam juntas.
func startsComment(b []byte, i int) bool {
	before := bytes.TrimRight(b[:i], " \t\r")
	if len(before) == 0 || bytes.IndexByte([]byte("\n;{},"), before[len(before)-1]) >= 0 {
		return true
	}
	if len(before) == i {
		return false
	}
	rest, _, _ := bytes.Cut(b[i+2:], []byte("\n"))
	rest = bytes.TrimSpace(rest)
	return len(rest) > 0 && bytes.IndexByte([]byte(";,)]{}"), rest[0]) < 0
}

// maskComments troca os comentários por espaços, sem mexer no tamanho nem nas quebras de linha.
// Textos ("...") e notas (`...`) ficam como estão.
func maskComments(text string) []byte {
	b := []byte(text)
	n := len(b)

	for i := 0; i < n; i++ {
		switch {
		case b[i] == '"' || b[i] == '`':
			quote := b[i]
			for i++; i < n && b[i] != quote && b[i] != '\n'; i++ {
				if quote == '"' && b[i] == '\\' {
					i++
				}
			}

		case b[i] == '-' && i+1 < n && b[i+1] == '-':
			if !startsComment(b, i) {
				i++
				continue
			}
			for ; i < n && b[i] != '\n'; i++ {
				b[i] = ' '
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
	unfoldKeyword = "unfold"  // começa cada forward reference gerada
	unfoldsFile   = "unfolds" // arquivo falso (@pushfile) que embrulha todas elas
)

// declModifiers são os modificadores que ficam antes do tipo na definição da
// função, mas que não pertencem à forward reference: o Carla não os aceita no
// `unfold` (`export T f = fn(...) {...}` -> `unfold T f = fn(...);`).
var declModifiers = map[string]bool{"export": true}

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
// do fim da anterior (`;`, `{`, `}`, `@_start`) ou de um marcador (@pushfile, @popfile,
// @addlines). id é o índice do nome da função.
func declStart(toks []ftok, id int) int {
	j := id - 1

	for ; j >= 0; j-- {
		t := toks[j]

		switch {
		case t.s == ";" || t.s == "{" || t.s == "}" || t.s == "@popfile" || t.s == "@_start":
			return j + 1
		case t.kind == 's' && j > 0 && toks[j-1].s == "@pushfile":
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
//
// Uma const também conta: ela pode ser o tamanho de um array na assinatura.
var typeKeywords = map[string]bool{"using": true, "struct": true, "enum": true, "union": true, "const": true}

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
// nível de cima que o contém. size é o tamanho do texto.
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
// `TIPO id = fn(params) ...` (toks[i] é o `fn`) e devolve onde ela deve entrar:
// logo depois da declaração do último tipo do arquivo que a assinatura usa, ou
// 0 (o topo). `[]dyn` conta como um uso de `string`.
//
// Modificadores no começo da declaração (`export`, ver declModifiers) não
// entram no `unfold`.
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
	for from < i-2 && declModifiers[toks[from].s] {
		from++
	}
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

// finalizeFunctions é o passo final do arquivo principal já expandido: copia a
// assinatura de cada função do nível de cima (fora de qualquer { }, inclusive
// de `namespace x { }`) como forward reference. Ela vai para o topo ou, se a
// assinatura usa tipos declarados no arquivo, logo depois da declaração do
// último deles:
//
//	@pushfile "unfolds"
//	unfold void a = fn();
//	@popfile
//
// Visibilidade de funções e namespaces não são conferidos aqui: é o Carla que decide.
func finalizeFunctions(content []byte) []byte {
	text := string(content)
	toks := scanFnTokens(maskComments(text))
	ends := topLevelEnds(toks, len(text))

	typeEnd := map[string]int{} // tipo -> byte onde termina a declaração dele
	var forwards []forward
	seen := map[string]bool{}

	var files []string // pilha dos @pushfile, só para pular o "unfolds"
	depth, plain := 0, 0
	var blocks []bool // para cada { aberto: é um `extend`?

	for i := 0; i < len(toks); i++ {
		t := toks[i]

		switch t.s {
		case "@pushfile":
			if i+1 < len(toks) && toks[i+1].kind == 's' && len(toks[i+1].s) >= 2 {
				files = append(files, trimQuotes(toks[i+1].s))
				i++
			}
			continue
		case "@popfile":
			if n := len(files); n > 0 {
				files = files[:n-1]
			}
			continue
		}

		if n := len(files); n > 0 && files[n-1] == unfoldsFile {
			continue // forward references: completamente ignoradas
		}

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

		if name, ok := typeDeclAt(toks, i); ok && plain == 0 {
			typeEnd[name] = ends[i]
		}

		if depth != 0 {
			continue
		}
		if id, ok := fnDefAt(toks, i); ok {
			if decl, pos, ok := forwardDecl(toks, i, id, typeEnd); ok && !seen[decl] {
				seen[decl] = true
				forwards = append(forwards, forward{pos, decl})
			}
		}
	}

	if len(forwards) == 0 {
		return content
	}

	groups := map[int][]string{}
	var positions []int
	for _, f := range forwards {
		if _, ok := groups[f.pos]; !ok {
			positions = append(positions, f.pos)
		}
		groups[f.pos] = append(groups[f.pos], f.decl)
	}
	slices.Sort(positions)

	var out strings.Builder
	last := 0
	for _, pos := range positions {
		out.WriteString(text[last:pos])

		block := pushFile(unfoldsFile) + strings.Join(groups[pos], "") + popFile
		if pos > 0 {
			block = " " + block
		}
		out.WriteString(block)
		last = pos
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

// PAssert trata `@assert CONDIÇÃO;` e `@assert CONDIÇÃO, "mensagem";`.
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
// literal de string.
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

// PPaste trata `a ## b` solto no código: cola os dois lados, `ab`.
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

// isMember diz se o token atual é o nome logo depois de um `.` ou de um `::`
// (`a.f`, `"texto"::f(...)`): esse nome pertence ao que está antes dele, então
// nunca é trocado por um define/macro/const. Com `::` isso só vale quando é
// uma chamada (`::abc(`); com `.` vale sempre.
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
		PMatch(file, data, false)
		return
	case "@for":
		PFor(file, data)
		return
	case "@zip":
		PZip(file, data)
		return
	}

	if member || slices.Contains(noDefineAfter, prev.Lex) {
		return
	}
	if m, ok := Macros[data.Lex]; ok {
		expandMacro(file, m, data, data)
	}
}

// ---------------------------------------------------------------- resolução em passada única (gap buffer)

// scanState é tudo o que o ResolveFile carrega de um token para o outro.
type scanState struct {
	pos         posT
	line        lineT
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
	if nl := bytes.LastIndexByte(g.file.Content[g.gapEnd:safePos], '\n'); nl >= 0 {
		g.file.GapCol = n - 1 - uint64(nl)
	} else {
		g.file.GapCol += n
	}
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
//	"aaaa" \ "bbb"    ->  "aaaa\nbbb"
//
// Os `@pushfile "path"` internos não são tocados.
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
	file.GapStart, file.GapEnd, file.GapCol = 0, 0, 0
	file.back = nil

	gb := gapBuf{file: file}
	var (
		prev, prev2 Token
		prevSnap    = scanState{}
		inRun       bool
		runSnap     scanState
	)

	for {
		pos, line := file.Position, file.Line
		if n := len(file.back); n > 0 {
			top := file.back[n-1]
			pos, line = top.Offset, top.Line
		}
		cur := scanState{pos: pos, line: line, prev: prev, prev2: prev2}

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
				case KUncert:
					PUncert(file, data)
				case KNullptr:
					PNullptr(file, data)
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
