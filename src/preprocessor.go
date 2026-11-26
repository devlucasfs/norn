package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const semicolonError = "An expression need be finished with a ;"

type EnumValue struct {
	Value      int64
	Expression string
	IsExpr     bool
}

// Exports guarda o que um arquivo marcou com `our`: é o que sobrevive ao pop
// e fica acessível, pelo namespace, para quem importa a lib.
// Sub guarda os namespaces de `extend lib.a.b { our ... }`.
type Exports struct {
	Name    string // nome da lib (vazio no arquivo principal)
	Defines map[string]string
	Enums   map[string]map[string]EnumValue
	Sub     map[string]*Exports
}

func newExports(name string) *Exports {
	return &Exports{
		Name:    name,
		Defines: map[string]string{},
		Enums:   map[string]map[string]EnumValue{},
		Sub:     map[string]*Exports{},
	}
}

var (
	Ginfo *Info

	// Estado com escopo: resolveScoped salva e restaura (o "pop").
	Defines    = map[string]string{}
	Enums      = map[string]map[string]EnumValue{}
	nsLibs     = map[string]*Exports{} // libs importadas neste escopo, por nome
	ourExports = newExports("")        // destino dos `our` neste escopo
	curNS      []string                // namespace do `extend` em que o Runner está

	// Estado global da compilação.
	alreadyDidImport []string
	libCache         = map[string]*Exports{} // libs já resolvidas, por caminho

	pragmaAlways = regexp.MustCompile(`^@pragma\s+always$`)
	outsideDown  = regexp.MustCompile(`^@outside\s+down(\s|\{|;|$)`)
	outsideUp    = regexp.MustCompile(`^@outside(\s|\{|;|$)`)

	// Tokens depois dos quais um identificador nunca é trocado por um define.
	// Enums usam outra regra: só são ignorados depois de ".".
	noDefineAfter = []string{"using", "ns_using", "const", "extend", "."}

	errSemi        = errors.New(semicolonError)
	errImport      = parenErr("import")
	errUncert      = parenErr("uncert")
	errConstName   = errors.New("A const need an identifier.")
	errNamespaceID = errors.New("@import namespace needs an identifier after '.'")
	errConstMember = errors.New("A const value needs an identifier after '.'")
	errEnumParen   = errors.New("An enum declaration needs parentheses.")
	errEnumIdent   = errors.New("Expected an identifier inside enum.")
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

// span devolve uma cópia de t com a coluna avançada em n (para marcar o fim de um token).
func span(t Token, n int) Token {
	t.Col += uint64(n)
	return t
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

// parenString lê `( "texto" )` e devolve o token da string.
func parenString(file *CarlaFile, err error) Token {
	AssertExpect(file, err, KLeftParen)
	str := AssertExpect(file, err, KString)
	AssertExpect(file, err, KRightParen)
	return str
}

// ---------------------------------------------------------------- escopo

// resolveScoped resolve text com Defines/Enums/libs próprios e restaura os
// anteriores no fim (o pop). O que for marcado com `our` vai para mod.
func resolveScoped(path, text string, mod *Exports) []byte {
	savedDefines, savedEnums, savedLibs, savedOur, savedNS := Defines, Enums, nsLibs, ourExports, curNS

	Defines = map[string]string{}
	Enums = map[string]map[string]EnumValue{}
	nsLibs = map[string]*Exports{}
	ourExports, curNS = mod, nil

	defer func() {
		Defines, Enums, nsLibs, ourExports, curNS = savedDefines, savedEnums, savedLibs, savedOur, savedNS
	}()

	file := NewCarlaFile(path)
	file.Content = []byte(text)

	return ResolveFile(&file)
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
// lib no começo do caminho é ignorado).
func ourScope() *Exports {
	e, path := ourExports, curNS
	if len(path) > 0 && path[0] == e.Name {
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

type extendFrame struct {
	path  []string
	depth int
}

// nsTracker acompanha, token a token, em qual bloco `extend a.b { ... }` o Runner está.
type nsTracker struct {
	depth   int
	frames  []extendFrame
	path    []string
	pending bool // viu `extend` e ainda está lendo o caminho
}

func (t *nsTracker) current() []string {
	if n := len(t.frames); n > 0 {
		return t.frames[n-1].path
	}
	return nil
}

func (t *nsTracker) feed(tok Token) {
	switch {
	case tok.Lex == "extend":
		t.pending, t.path = true, nil
	case t.pending && tok.Lex == ".":
	case t.pending && tok.Kind == KIdentifier:
		t.path = append(t.path, tok.Lex)
	case tok.Lex == "{":
		t.depth++
		if t.pending {
			t.frames = append(t.frames, extendFrame{t.path, t.depth})
		}
		t.pending = false
	case tok.Lex == "}":
		if n := len(t.frames); n > 0 && t.frames[n-1].depth == t.depth {
			t.frames = t.frames[:n-1]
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
	if !bypass && slices.Contains(alreadyDidImport, path) {
		return ""
	}

	content, _ := os.ReadFile(path)
	text := string(content)

	if first, rest, _ := strings.Cut(text, "\n"); pragmaAlways.MatchString(first) {
		return rest
	}

	if !bypass {
		alreadyDidImport = append(alreadyDidImport, path)
	}
	return text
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

func readStatement(lines []string, i int) (string, int) {
	return readLines(lines, i, func(line string) bool {
		code, _, _ := strings.Cut(line, "--")
		return strings.HasSuffix(strings.TrimSpace(code), ";")
	})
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
		case strings.HasPrefix(trimmed, "using "):
			emit(&outB, readStatement)
		case isDirective(trimmed, "extend"):
			emit(&outB, readBlock)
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

// ConstImportNamespace importa a lib. O arquivo é resolvido em escopo próprio:
// o que não for `our` morre ali; o que for `our` fica em libCache e passa a ser
// acessível como lib.nome neste escopo.
func ConstImportNamespace(file *CarlaFile, namespace, str string, fields []string, _const, semi Token, our bool) {
	filePath := ValidatePath(trimQuotes(str))
	lib := strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))

	if namespace == lib {
		fatalf("const '%s' can't have the same name as the imported lib '%s'", namespace, lib)
	}

	target := lib
	if len(fields) > 0 {
		target += "." + strings.Join(fields, ".")
	}
	DefineConst(namespace, target, our)

	code := ""
	if libCache[filePath] == nil && !slices.Contains(alreadyDidImport, filePath) {
		mod := newExports(lib)
		libCache[filePath] = mod // antes de resolver, para imports circulares não entrarem em loop

		resolved := resolveScoped(filePath, GetFileContent(filePath, true), mod)
		up, outside, inside := ExtractNamespaceBlocks(string(resolved))
		code = up +
			"using " + lib + " = int;\n\n" +
			"extend " + lib + " {\n" +
			inside +
			"}\n" +
			outside + "\n"
	}

	if mod := libCache[filePath]; mod != nil {
		nsLibs[lib] = mod
	}

	replace(file, _const, span(semi, 1), code)
}

func DettachImport(file *CarlaFile, str string, dettach, semi Token) {
	content := GetFileContent(ValidatePath(trimQuotes(str)), false)
	replace(file, dettach, span(semi, 1), content)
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

// ConstValue trata `const x := <valor>;`: apaga a declaração e registra x em
// Defines, para os usos serem trocados nas próximas passadas. Aceita um valor
// simples ou um caminho com pontos (a.b.c) seguido de ';'; qualquer outra
// forma (chamadas, operadores) passa intacta.
func ConstValue(file *CarlaFile, name, value, _const Token, our bool) {
	if value.Lex == name.Lex {
		fatalf("const '%s' refers to itself", name.Lex)
	}

	var members strings.Builder
	next := file.Next()
	for ; next.Lex == "."; next = file.Next() {
		members.WriteString("." + AssertExpect(file, errConstMember, KIdentifier).Lex)
	}

	if next.Kind != KSemi {
		file.Back(next)
		return
	}

	head := value.Lex
	if resolved, ok := Defines[head]; ok {
		head = resolved // const b := a.x;  ->  usa o valor final de a
	}
	DefineConst(name.Lex, head+members.String(), our)

	replace(file, _const, span(next, 1), "")
}

// PConst trata `const ...`. Em `our const`, data é o token `our`, para que ele
// seja removido junto com a declaração.
func PConst(file *CarlaFile, data Token, our bool) {
	name := AssertExpect(file, errConstName, KIdentifier)
	if AssertExpect(file, nil, KGenericSign, KSign).Kind != KGenericSign {
		return
	}

	id := expectValue(file)
	if id.Kind == KIdentifier && id.Lex == "@import" {
		ConstImport(file, name, data, our)
	} else {
		ConstValue(file, name, id, data, our)
	}
}

// ---------------------------------------------------------------- demais builtins

// POur trata `our using ...` e `our const ...`. Devolve false se o `our` não
// vem antes de using/const (nesse caso ele é só um identificador comum).
func POur(file *CarlaFile, our Token) bool {
	switch peek(file).Kind {
	case KUsing:
		file.Next()
		PUsing(file, our, true)
	case KConst:
		file.Next()
		PConst(file, our, true)
	default:
		return false
	}
	return true
}

func PDettach(file *CarlaFile, data Token) {
	id := expectValue(file)
	if id.Kind != KIdentifier || id.Lex != "@import" {
		return
	}

	str := parenString(file, errImport)
	semi := AssertExpect(file, errSemi, KSemi)

	DettachImport(file, str.Lex, data, semi)
}

func PStart(file *CarlaFile, data Token) {
	replace(file, data, peek(file), "..@import(\"entry\");\n")
}

func PNullptr(file *CarlaFile, data Token) {
	replace(file, data, peek(file), "\"\" as generic_ptr")
}

func PUncert(file *CarlaFile, data Token) {
	AssertExpect(file, errUncert, KLeftParen)
	ty := AssertExpect(file, errUncert, KIdentifier)
	paren := AssertExpect(file, errUncert, KRightParen)

	replace(file, data, span(paren, 1), fmt.Sprintf("|%s, error|", ty.Lex))
}

// ---------------------------------------------------------------- enums

// enumExpr lê `( ... )` de um expr(...) (o "expr" já foi consumido) e junta os tokens com espaços.
func enumExpr(file *CarlaFile) string {
	AssertExpect(file, errEnumParen, KLeftParen)

	var parts []string
	for depth := 1; depth > 0; {
		part := file.Next()

		switch part.Kind {
		case KEOF:
			fatalf("Unexpected EOF inside enum expression.")
		case KLeftParen:
			depth++
		case KRightParen:
			depth--
		}

		if depth > 0 {
			parts = append(parts, part.Lex)
		}
	}
	return strings.Join(parts, " ")
}

func enumInt(token Token) int64 {
	if token.Kind != KInteger {
		fatalf("Expected an integer or expr() as enum value.")
	}

	parsed, err := strconv.ParseInt(token.Lex, 0, 64)
	if err != nil {
		fatalf("Invalid enum value: %s", token.Lex)
	}
	return parsed
}

// PUsingEnum trata `using nome = enum(...)`. Em `our using`, data é o token `our`.
func PUsingEnum(file *CarlaFile, data, id Token, our bool) {
	AssertExpect(file, errEnumParen, KLeftParen)

	values := map[string]EnumValue{}
	var current int64

	for {
		token := AssertExpect(file, errEnumIdent, KIdentifier, KRightParen)
		if token.Kind == KRightParen {
			break
		}

		value := EnumValue{Value: current}
		next := file.Next()

		if next.Kind == KSign && next.Lex == "=" {
			if next = file.Next(); next.Lex == "expr" {
				value.Expression, value.IsExpr = enumExpr(file), true
			} else {
				value.Value = enumInt(next)
			}
			next = file.Next()
		}

		if _, exists := values[token.Lex]; exists {
			fatalf("Duplicate enum identifier: %s", token.Lex)
		}
		values[token.Lex] = value
		current = value.Value + 1

		if next.Kind == KRightParen {
			break
		}
		if next.Kind != KComma {
			fatalf("Expected ',' or ')' inside enum.")
		}
	}

	if _, exists := Enums[id.Lex]; exists {
		return
	}
	Enums[id.Lex] = values
	if our {
		ourScope().Enums[id.Lex] = values
	}

	semi := AssertExpect(file, errSemi, KSemi)
	replace(file, data, span(semi, 1), "")
}

// enumMember lê `.membro` e troca [start, membro] pelo valor do enum.
func enumMember(file *CarlaFile, start Token, values map[string]EnumValue) {
	dot := file.Next()
	if dot.Lex != "." {
		file.Back(dot)
		return
	}

	member := AssertExpect(file, nil, KIdentifier)
	value, ok := values[member.Lex]
	if !ok {
		return
	}

	code := strconv.FormatInt(value.Value, 10)
	if value.IsExpr {
		code = value.Expression
	}

	replace(file, start, span(member, len(member.Lex)), code)
}

// PEnumValue resolve `enum.membro` (enum do escopo atual) e, para libs
// importadas, `lib.const` e `lib.enum.membro` (só o que a lib marcou com `our`).
func PEnumValue(file *CarlaFile, data Token) {
	if values, ok := Enums[data.Lex]; ok {
		enumMember(file, data, values)
		return
	}

	ns, ok := nsLibs[data.Lex]
	for ok {
		dot := file.Next()
		if dot.Lex != "." {
			file.Back(dot)
			return
		}

		name := AssertExpect(file, nil, KIdentifier)
		if target, found := ns.Defines[name.Lex]; found {
			replace(file, data, span(name, len(name.Lex)), target)
			return
		}
		if values, found := ns.Enums[name.Lex]; found {
			enumMember(file, data, values)
			return
		}

		ns, ok = ns.Sub[name.Lex] // desce: lib.routines.CRoutineDefault...
	}
}

// PUsing trata `using nome = enum(...)`; qualquer outro using passa intacto.
func PUsing(file *CarlaFile, data Token, our bool) {
	id := file.Next()
	if id.Kind != KIdentifier {
		return
	}
	if file.Next().Kind != KSign {
		return
	}
	if file.Next().Lex == "enum" {
		PUsingEnum(file, data, id, our)
	}
}

// ---------------------------------------------------------------- driver

func Runner(file *CarlaFile) {
	var (
		prev Token
		ns   nsTracker
	)

	for {
		data := file.Next()
		if data.Kind == KEOF {
			return
		}

		curNS = ns.current()
		ns.feed(data)

		switch data.Kind {
		case KUsing:
			PUsing(file, data, false)
		case KConst:
			PConst(file, data, false)
		case KStart:
			PStart(file, data)
		case KUncert:
			PUncert(file, data)
		case KNullptr:
			PNullptr(file, data)
		case KDettach:
			PDettach(file, data)
		case KIdentifier:
			target, isDefine := Defines[data.Lex]

			switch {
			case data.Lex == "our" && POur(file, data):
			case isDefine && !slices.Contains(noDefineAfter, prev.Lex):
				replace(file, data, span(data, len(data.Lex)), target)
			case prev.Lex != ".":
				PEnumValue(file, data)
			}
		}

		prev = data

		if len(file.Slice) > 0 {
			return
		}
	}
}

func ResolveFile(file *CarlaFile) []byte {
	for {
		file.Position, file.Line = 0, 0
		file.Length = uint64(len(file.Content))

		Runner(file)

		if len(file.Slice) == 0 {
			return file.Content
		}

		file.Content = ReplaceAll(file.Content, file.Slice)
		file.Slice = nil
	}
}

func ResolveText(path, text string) []byte {
	return resolveScoped(path, text, newExports(""))
}

func Parser(info *Info) []byte {
	Ginfo = info
	Defines = map[string]string{}
	Enums = map[string]map[string]EnumValue{}
	nsLibs = map[string]*Exports{}
	ourExports, curNS = newExports(""), nil
	libCache = map[string]*Exports{}
	alreadyDidImport = nil

	file := NewCarlaFile(info.Main)
	return ResolveFile(&file)
}
