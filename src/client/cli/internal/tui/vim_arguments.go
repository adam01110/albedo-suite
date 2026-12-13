package tui

import (
	"unicode"

	tea "charm.land/bubbletea/v2"
)

// Capture literal arguments before parsing counts or normal-mode commands.
// vimArgumentOperators are the operators a find or text object can follow;
// "" is a bare motion.
var vimArgumentOperators = map[string]bool{"": true, "d": true, "c": true, "y": true}

// vimFindKeys are the motions that take a character, and the key that
// repeats each in the other direction.
var vimFindKeys = map[string]string{"f": "F", "F": "f", "t": "T", "T": "t"}

func (m *ChatModel) vimAwaitArgument(input vimInput) (tea.Cmd, bool) {
	key := input.key
	if !vimArgumentOperators[input.operator] {
		return nil, false
	}
	if key == ";" || key == "," {
		return m.vimRepeatFind(input), true
	}
	_, find := vimFindKeys[key]
	if find || (input.operator == "" && key == "r") || (input.operator != "" && (key == "i" || key == "a")) {
		m.vim.argument = &input
		return nil, true
	}
	return nil, false
}

// vimRepeatFind repeats the last find, reversed for ",".
func (m *ChatModel) vimRepeatFind(input vimInput) tea.Cmd {
	if m.vim.lastFind == "" {
		return nil
	}
	reverse := input.key == ","
	input.key = m.vim.lastFind
	if reverse {
		input.key = vimFindKeys[input.key]
	}
	return m.vimFind(input, m.vim.lastChar, true)
}

func (m *ChatModel) vimArgument(input vimInput, key string) tea.Cmd {
	chars := []rune(key)
	if len(chars) != 1 {
		return nil
	}
	if input.key == "i" || input.key == "a" {
		before := m.vimSnapshot()
		if span, ok := vimTextObject([]rune(before.text), before.pos, chars[0], input.key == "a", input.count); ok {
			return m.vimApplyOperator(input.operator, span, before)
		}
		return nil
	}
	if input.key == "r" {
		before := m.vimSnapshot()
		_, end := vimBounds([]rune(before.text), before.pos)
		if end-before.pos < input.count {
			return nil
		}
		text := []rune(before.text)
		for i := before.pos; i < before.pos+input.count; i++ {
			text[i] = chars[0]
		}
		m.TextArea.SetValue(string(text))
		m.vimPosition(before.pos + input.count - 1)
		m.vimRemember(before)
		m.syncLayout()
		return nil
	}
	return m.vimFind(input, chars[0], false)
}

func (m *ChatModel) vimFind(input vimInput, char rune, repeat bool) tea.Cmd {
	before := m.vimSnapshot()
	text := []rune(before.text)
	start, end := vimBounds(text, before.pos)
	direction := 1
	if input.key == "F" || input.key == "T" {
		direction = -1
	}
	target := before.pos
	if repeat && (input.key == "t" || input.key == "T") {
		target += direction
	}
	target, found := vimFindTarget(text[:end], start, target, direction, input.count, char)
	if !found {
		return nil
	}
	if !repeat {
		m.vim.lastFind, m.vim.lastChar = input.key, char
	}
	if input.key == "t" || input.key == "T" {
		target -= direction
	}
	if input.operator == "" {
		m.vimPosition(target)
		return nil
	}
	a, b := min(before.pos, target), max(before.pos, target)
	if direction > 0 {
		b++
	}
	// Backward find is inclusive; backward till excludes the current character.
	if input.key == "F" {
		b++
	}
	if a == b {
		return nil
	}
	return m.vimApplyOperator(input.operator, vimRange{a, b, false, string(text[a:b])}, before)
}

var vimObjectPairs = map[rune][2]rune{'(': {'(', ')'}, ')': {'(', ')'}, 'b': {'(', ')'}, '[': {'[', ']'}, ']': {'[', ']'}, '{': {'{', '}'}, '}': {'{', '}'}, 'B': {'{', '}'}, '<': {'<', '>'}, '>': {'<', '>'}, '\'': {'\'', '\''}, '"': {'"', '"'}, '`': {'`', '`'}}

func vimTextObject(text []rune, pos int, object rune, around bool, count int) (vimRange, bool) {
	if pos >= len(text) {
		return vimRange{}, false
	}
	if object == 'w' || object == 'W' {
		return vimWordObject(text, pos, object, around, count)
	}
	pair, ok := vimObjectPairs[object]
	if !ok {
		return vimRange{}, false
	}
	var a, b int
	if pair[0] == pair[1] {
		if count != 1 {
			return vimRange{}, false
		}
		a, b = vimQuotePair(text, pos, pair[0])
	} else {
		a, b = vimBracketPair(text, pos, pair, count)
	}
	if a < 0 || b < 0 {
		return vimRange{}, false
	}
	if around {
		b++
	} else {
		a++
	}
	return vimRange{a, b, false, string(text[a:b])}, true
}

// vimWordObject selects count words; words, their whitespace and counts stay
// on the cursor's logical line.
func vimWordObject(text []rune, pos int, object rune, around bool, count int) (vimRange, bool) {
	start, end := vimBounds(text, pos)
	if pos == end {
		return vimRange{}, false
	}
	class := vimObjectClass(object)
	a, c := pos, class(text[pos])
	for a > start && class(text[a-1]) == c {
		a--
	}
	b := vimRunEnd(text, pos, end, class)
	for range count - 1 {
		b = vimSkipSpace(text, b, end)
		if b == end {
			break
		}
		b = vimRunEnd(text, b, end, class)
	}
	if around {
		a, b = vimAroundWord(text, a, b, start, end, c == 0, class)
	}
	return vimRange{a, b, false, string(text[a:b])}, true
}

// vimObjectClass classes runes for a word object: W joins every non-space.
func vimObjectClass(object rune) func(rune) int {
	return func(r rune) int {
		if object == 'W' && !unicode.IsSpace(r) {
			return 1
		}
		return vimClass(r)
	}
}

// vimRunEnd is where the run of one class starting at i ends.
func vimRunEnd(text []rune, i, end int, class func(rune) int) int {
	c := class(text[i])
	for i < end && class(text[i]) == c {
		i++
	}
	return i
}

// vimAroundWord widens an inner word [a, b) to its "around" object: from
// space, the following word; otherwise the trailing space, else the leading.
func vimAroundWord(text []rune, a, b, start, end int, fromSpace bool, class func(rune) int) (int, int) {
	if fromSpace && b < end {
		return a, vimRunEnd(text, b, end, class)
	}
	old := b
	b = vimSkipSpace(text, b, end)
	if b == old {
		for a > start && unicode.IsSpace(text[a-1]) {
			a--
		}
	}
	return a, b
}

// vimSkipSpace is the first non-space at or after i, or end.
func vimSkipSpace(text []rune, i, end int) int {
	for i < end && unicode.IsSpace(text[i]) {
		i++
	}
	return i
}

// vimQuotePair finds the unescaped quotes on the cursor's line that enclose
// pos or follow it, or -1, -1.
func vimQuotePair(text []rune, pos int, quote rune) (int, int) {
	start, end := vimBounds(text, pos)
	a, b := -1, -1
	for i := start; i < end; i++ {
		if text[i] != quote || (i > start && text[i-1] == '\\') {
			continue
		}
		if a == -1 {
			a = i
		} else {
			b = i
			if pos <= b {
				break
			}
			a, b = -1, -1
		}
	}
	return a, b
}

// vimBracketPair finds the count-th pair containing pos, innermost first, or
// -1, -1. A stack finds the innermost containing pair, then outer ones.
func vimBracketPair(text []rune, pos int, pair [2]rune, count int) (int, int) {
	stack := []int{}
	for i, r := range text {
		if r == pair[0] {
			stack = append(stack, i)
		}
		if r == pair[1] && len(stack) > 0 {
			left := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if left <= pos && pos <= i {
				count--
				if count == 0 {
					return left, i
				}
			}
		}
	}
	return -1, -1
}

// vimFindTarget steps from pos in direction to the count-th char within
// text[start:], or reports that the line has too few.
func vimFindTarget(text []rune, start, pos, direction, count int, char rune) (int, bool) {
	for range count {
		pos += direction
		for pos >= start && pos < len(text) && text[pos] != char {
			pos += direction
		}
		if pos < start || pos >= len(text) {
			return pos, false
		}
	}
	return pos, true
}
