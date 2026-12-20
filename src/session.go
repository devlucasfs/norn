package main

import (
	"maps"
	"slices"
)

// Uma sessão processa um programa inteiro, arquivo por arquivo. Quem resolve os `@import` é o
// Carla; o Norn só guarda quais macros valem em cada arquivo:
//
//	push("a.crl")
//	process(texto de a.crl, até o primeiro import)
//	    push("b.crl")              b começa com todos os macros que a tem até aqui
//	    process(texto de b.crl)
//	    pop()
//	use("b.crl", false)            a recebe os macros que b marcou com `our`
//	process(resto de a.crl)
//	pop()

// exports guarda o que um arquivo marcou com `our`.
type exports struct {
	macros  map[string]*Macro
	matches map[string][]*MatchRule
}

func newExports() *exports {
	return &exports{macros: map[string]*Macro{}, matches: map[string][]*MatchRule{}}
}

// fileScope é o arquivo que está sendo processado.
type fileScope struct {
	path      string
	line      int             // linha do arquivo onde começa o trecho atual
	our       *exports        // o que ele expõe
	inherited map[string]bool // macros que vieram de quem o importou: ele pode ter os dele

	outer        *fileScope // quem o importou, e os macros que valiam lá
	outerMacros  map[string]*Macro
	outerMatches map[string][]*MatchRule
}

var (
	scope   *fileScope
	exposed map[string]*exports // por arquivo
)

func open() {
	Macros = map[string]*Macro{}
	Matches = map[string][]*MatchRule{}
	expansions = 0
	exposed = map[string]*exports{}
	scope = &fileScope{path: "<no file>", our: newExports(), inherited: map[string]bool{}}
}

func push(path string) {
	next := &fileScope{
		path:         path,
		line:         1,
		our:          newExports(),
		inherited:    map[string]bool{},
		outer:        scope,
		outerMacros:  Macros,
		outerMatches: Matches,
	}
	for name := range Macros {
		next.inherited[name] = true
	}

	// o arquivo mexe em cópias: o que é dele só sai com `our`
	Macros = maps.Clone(Macros)
	matches := map[string][]*MatchRule{}
	for anchor, rules := range Matches {
		matches[anchor] = slices.Clone(rules)
	}
	Matches = matches

	exposed[path] = next.our
	scope = next
}

func pop() {
	if scope.outer == nil {
		fatalf("pop without a push")
	}
	Macros, Matches = scope.outerMacros, scope.outerMatches
	scope = scope.outer
}

// process resolve os macros de um trecho do arquivo atual, que começa na linha line dele.
func process(text string, line int) string {
	scope.line = line
	file := NewCarlaFile(string(maskComments(text))) // o que está num comentário não é código
	return string(ResolveFile(&file))
}

// use traz para o arquivo atual os macros que path expôs. Com our, eles também são expostos para
// quem importar o arquivo atual.
func use(path string, our bool) {
	from := exposed[path]
	if from == nil {
		fatalf("%s wasn't processed yet", path)
	}

	for name, m := range from.macros {
		if cur := Macros[name]; cur != nil && cur != m && !scope.inherited[name] {
			fatalf("%s: @define '%s', exposed by %s, conflicts with a @define of the same name", scope.path, name, path)
		}
		delete(scope.inherited, name)
		Macros[name] = m
		if our {
			scope.our.macros[name] = m
		}
	}

	for _, rules := range from.matches {
		for _, rule := range rules {
			addRule(Matches, rule)
			if our {
				addRule(scope.our.matches, rule)
			}
		}
	}
}

// addRule põe uma regra de @match, se ela já não estiver lá.
func addRule(set map[string][]*MatchRule, rule *MatchRule) {
	if !slices.Contains(set[rule.Anchor], rule) {
		set[rule.Anchor] = append(set[rule.Anchor], rule)
	}
}

// guard roda f e devolve o erro do código processado, se houve um ("" se não houve).
func guard(f func()) (err string) {
	defer func() {
		switch e := recover().(type) {
		case nil:
		case failure:
			err = string(e)
		default:
			panic(e)
		}
	}()
	f()
	return ""
}

func init() {
	LexerInit()
	open()
}
