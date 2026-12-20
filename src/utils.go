package main

import "slices"

func AssertExpect(file *CarlaFile, err error, kinds ...uint64) Token {
	data := file.Next()

	if slices.Contains(kinds, data.Kind) {
		return data
	}

	DefaultOutputs.Expected(data, err, kinds)
	return Token{}
}
