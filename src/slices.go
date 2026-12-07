package main

func PositionOffset(content []byte, pos Token) int {
	if pos.Line == 0 {
		return int(pos.Col)
	}

	line := uint64(0)
	offset := 0

	for offset < len(content) {
		if line == pos.Line {
			return offset + int(pos.Col)
		}

		if content[offset] == '\n' {
			line++
		}

		offset++
	}

	if line == pos.Line {
		return offset + int(pos.Col)
	}

	return len(content)
}

func ReplaceSlice(content []byte, replace ReplaceTokens) []byte {
	start := PositionOffset(content, replace.Start)
	end := PositionOffset(content, replace.End)

	if start < 0 {
		start = 0
	}

	if end < start {
		end = start
	}

	if start > len(content) {
		start = len(content)
	}

	if end > len(content) {
		end = len(content)
	}

	result := make([]byte, 0, len(content)-(end-start)+len(replace.Code))

	result = append(result, content[:start]...)
	result = append(result, replace.Code...)
	result = append(result, content[end:]...)

	return result
}

func ReplaceAll(content []byte, replacements []ReplaceTokens) []byte {
	if len(replacements) == 0 {
		return content
	}

	out := make([]byte, 0, len(content))
	last := 0

	for _, r := range replacements {
		start := int(r.Start.Offset)
		end := int(r.End.Offset)

		if start < last {
			start = last
		}
		if end < start {
			end = start
		}
		if start > len(content) {
			start = len(content)
		}
		if end > len(content) {
			end = len(content)
		}

		out = append(out, content[last:start]...)
		out = append(out, r.Code...)
		last = end
	}

	out = append(out, content[last:]...)
	return out
}
