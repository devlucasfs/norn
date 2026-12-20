# Norn precompiler

Norn is the [**Carla language**](https://github.com/devlucasfs/carla) official precompiler. When u download Carla, Norn is already downloaded too. 

It is a C shared library, `libnorn.so`, that Carla loads. Build it with Go and a C compiler:

```sh-session
sh scripts/x86_64-linux-build.sh      # build/libnorn.so
```

## What it does

| Directive | Use |
| --- | --- |
| `@define`, `@redef`, `@undef` | Macros |
| `@match` | Macros with a pattern |
| `@for`, `@zip` | Repeat code |
| `@if`, `@elseif`, `@else`, `@assert` | Conditions over macros |
| `@embed("./file")` | The text of a file, from the folder of the one that uses it |

It also declares each function at the top of its file, so it can be used before its definition.

`@import`, `@outside`, `@_start` and `const` belong to Carla: Norn leaves them as they are.

## Macros between files

Norn handles one file at a time, and Carla tells it when a file starts and ends:

- a file starts with **all** the macros that the one that imports it has at that point, and can define its own with the same names;
- who imports a file gets only the macros that it marked with `our` (`our @define`, `our @redef`, `our @match`).

## The API

It is in [`src/api.go`](./src/api.go). The functions that return an error give `NULL` when everything went well, and every text that they return has to be freed with `norn_free`.

```c
void  norn_open(void);                                    // new session, without macros
char *norn_push(char *path);                              // starts a file
char *norn_process(char *text, int line, char **out);     // expands a piece of it, which starts at `line`
char *norn_use(char *path, int our);                      // brings the `our` macros of another file
char *norn_pop(void);                                     // ends the file
char *norn_forwards(char *text, char **out);              // adds the declarations of the functions
void  norn_free(char *text);
```

The session is global: use it from one thread at a time.
