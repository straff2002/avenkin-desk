package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// A permission prompt in words. The person approves what will run, not what the agent says about it:
// a prompt may be approved by ear only when everything about it is in the spoken line.

const (
	maxSpokenRunes  = 160
	maxDetailRunes  = 6000
	maxSaysRunes    = 300
	maxArgumentName = 80 // the name of a tool's argument

	deleteFile = "delete file" // no agent's tool: this program's own name for a deletion by Codex
)

type approval struct {
	Spoken      string
	Detail      string
	NeedsScreen bool
	Cut         bool // the phone isn't shown all of it
}

func describe(tool, says, input string) approval {
	name := strings.Join(strings.FieldsFunc(cleanLine(tool, 120), func(r rune) bool { return r == '_' }), " ")
	if strings.HasPrefix(tool, "mcp__") {
		name = strings.TrimPrefix(name, "mcp ")
	}
	if name == "" {
		name = "unnamed"
	}
	isShell := tool == "Bash" || tool == "PowerShell"
	fields, order, whole := readInput(input)
	if isShell && fields["command"] != "" {
		// The agent's own words for its command are shown as that, and are no part of what runs.
		if says == "" {
			says = fields["description"]
		}
		order = without(order, "description")
	}
	cut := !whole
	elided := strings.Contains(input, "⋯") // Claude Code's mark where it shortens a prompt it passes on
	hidden := hasHidden(input)
	for key, value := range fields {
		hidden = hidden || hasHidden(key) || hasHidden(value)
		cut = cut || len([]rune(key)) > maxArgumentName
	}
	if len([]rune(fields["file_path"])) > maxPromptRunes {
		cut = true
	}

	var spoken string
	var detail strings.Builder
	complete := !cut && !elided && !hidden
	command, isCommand := fields["command"]
	isCommand = isCommand && isShell
	verb := map[string]string{"Write": "Write the file ", "Edit": "Change the file ", deleteFile: "Delete the file "}[tool]
	switch {
	case isCommand:
		spoken = "Run this command: " + cleanBlock(command)
		complete = complete && len(order) == 1 && isPlain(command)
		detail.WriteString("Run this command:\n" + showHidden(command))
		order = without(order, "command")
	case verb != "" && fields["file_path"] != "":
		spoken = verb + cleanLine(fields["file_path"], maxPromptRunes) + "."
		complete = false
		detail.WriteString(verb + cleanLine(showHidden(fields["file_path"]), maxPromptRunes))
		order = without(order, "file_path")
	case whole && len(order) == 0:
		spoken = "Use the tool " + name + "."
		detail.WriteString("Use the tool " + name)
	case whole && len(order) == 1:
		spoken = "Use the tool " + name + " with " + argumentName(order[0]) + ": " + cleanBlock(fields[order[0]])
		complete = complete && isPlain(order[0]) && isPlain(fields[order[0]])
		detail.WriteString("Use the tool " + name)
	default:
		spoken = "Use the tool " + name + "."
		complete = false
		detail.WriteString("Use the tool " + name)
		if !whole {
			detail.WriteString("\n" + showHidden(input))
		}
	}
	for _, key := range order {
		detail.WriteString("\n" + argumentName(showHidden(key)) + ": " + showHidden(fields[key]))
	}
	shown := []rune(detail.String())
	if len(shown) > maxDetailRunes {
		shown, cut, complete = shown[:maxDetailRunes], true, false
	}
	a := approval{Detail: string(shown), NeedsScreen: !complete || cut, Cut: cut}
	if cut {
		a.Detail += "\n\nPart of this is left out. The whole of it is on your computer."
	} else if elided {
		a.Detail += "\n\nPart of this may be left out, where it shows ⋯. The whole of it is on your computer."
	}
	if hidden {
		a.Detail += "\n\nThis contains hidden characters. Each is shown as its code, such as <U+200B>."
	}
	if says = cleanLine(says, maxSaysRunes); says != "" {
		a.Detail += "\n\nThe agent says: " + says
	}
	if len([]rune(spoken)) > maxSpokenRunes {
		a.NeedsScreen = true
		spoken = "Use the tool " + name + "."
		if isCommand {
			spoken = "Run a command that is too long to read out."
		}
	}
	a.Spoken = spoken
	return a
}

// readInput is the tool's arguments by name. False means they weren't whole, readable JSON.
func readInput(input string) (map[string]string, []string, bool) {
	var raw map[string]json.RawMessage
	if json.Unmarshal([]byte(input), &raw) != nil || raw == nil {
		return map[string]string{}, nil, false
	}
	fields, order := map[string]string{}, []string{}
	for key, value := range raw {
		var words string
		if json.Unmarshal(value, &words) != nil {
			var b bytes.Buffer
			_ = json.Compact(&b, value)
			words = b.String()
		}
		fields[key] = words
		order = append(order, key)
	}
	sort.Strings(order)
	return fields, order, true
}

// argumentName is the argument's name as shown and said. A description is the agent's own, and says so.
func argumentName(key string) string {
	if key == "description" {
		return "description (the agent's words)"
	}
	return cleanLine(key, maxArgumentName)
}

func without(list []string, item string) []string {
	var out []string
	for _, s := range list {
		if s != item {
			out = append(out, s)
		}
	}
	return out
}

// isPlain is whether hearing it is as good as reading it. Only what is listed here is: a voice drops or
// blurs every other mark, and a letter from another alphabet can look the same and sound different.
func isPlain(s string) bool {
	for _, r := range s {
		letter := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
		if !letter && !(r >= '0' && r <= '9') && !strings.ContainsRune(" ._/:,@+-", r) {
			return false
		}
	}
	return true
}

// isHidden is a character that shows as nothing, or changes how the ones around it show.
func isHidden(r rune) bool {
	switch r {
	case '\n', '\t':
		return false
	case unicode.ReplacementChar, '\u2028', '\u2029', '\u115f', '\u1160', '\u3164', '\uffa0': // the last four are blank letters
		return true
	}
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
}

func hasHidden(s string) bool {
	return strings.ContainsFunc(strings.ReplaceAll(s, "\r\n", "\n"), isHidden)
}

// cleanBlock drops control and invisible characters and keeps the lines.
func cleanBlock(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if isHidden(r) {
			return -1
		}
		return r
	}, s))
}

// showHidden is cleanBlock for something about to be approved: what is hidden shows as its code, because
// leaving it out could make the rest read as something else.
func showHidden(s string) string {
	var b strings.Builder
	for _, r := range strings.ReplaceAll(s, "\r\n", "\n") {
		if isHidden(r) {
			fmt.Fprintf(&b, "<U+%04X>", r)
		} else {
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

func cleanLine(s string, limit int) string {
	r := []rune(strings.Join(strings.Fields(cleanBlock(s)), " "))
	if len(r) > limit {
		return string(r[:limit]) + "…"
	}
	return string(r)
}
