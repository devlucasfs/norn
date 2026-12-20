package main

/*
#include <stdlib.h>
*/
import "C"

import "unsafe"

// A API em C da biblioteca (ver norn.h). Uma sessão por processo, usada por uma thread de cada vez.
//
// As funções que devolvem `char *` de erro devolvem NULL quando deu certo. Todo texto devolvido é
// de quem chamou, que o solta com norn_free.

func main() {} // exigido pelo -buildmode=c-shared

func cError(msg string) *C.char {
	if msg == "" {
		return nil
	}
	return C.CString(msg)
}

// norn_open começa uma sessão nova, sem nenhum macro.
//
//export norn_open
func norn_open() { open() }

// norn_push começa um arquivo, que recebe os macros do atual.
//
//export norn_push
func norn_push(path *C.char) *C.char {
	p := C.GoString(path)
	return cError(guard(func() { push(p) }))
}

// norn_pop termina o arquivo atual e volta para o anterior.
//
//export norn_pop
func norn_pop() *C.char { return cError(guard(pop)) }

// norn_use traz para o arquivo atual os macros `our` de um arquivo já começado; com our != 0,
// também os expõe para quem importar o atual.
//
//export norn_use
func norn_use(path *C.char, our C.int) *C.char {
	p := C.GoString(path)
	return cError(guard(func() { use(p, our != 0) }))
}

// norn_process resolve um trecho do arquivo atual, que começa na linha line dele. O resultado vai
// em *out.
//
//export norn_process
func norn_process(text *C.char, line C.int, out **C.char) *C.char {
	t := C.GoString(text)
	return cError(guard(func() { *out = C.CString(process(t, int(line))) }))
}

// norn_forwards põe no texto de um arquivo inteiro, já processado, a declaração (`unfold`) de cada
// função dele, para que possam ser usadas antes da definição.
//
//export norn_forwards
func norn_forwards(text *C.char, out **C.char) *C.char {
	t := C.GoString(text)
	return cError(guard(func() { *out = C.CString(string(finalizeFunctions([]byte(t)))) }))
}

//export norn_free
func norn_free(text *C.char) { C.free(unsafe.Pointer(text)) }
