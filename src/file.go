package main

type ReplaceTokens struct {
	Start Token
	End   Token
	Code  string
}

type CarlaFile struct {
	Slice []ReplaceTokens

	Position uint64
	Length   uint64
	Line     uint64
	GapStart uint64
	GapEnd   uint64
	Content  []byte
	back     []Token
}

func NewCarlaFile(text string) CarlaFile {
	return CarlaFile{Content: []byte(text), Length: uint64(len(text))}
}
