// Package picker provides a line-oriented, searchable terminal selector.
// It deliberately depends only on streams so callers can use terminals, pipes,
// or deterministic test inputs without terminal-specific state.
package picker

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const maxDisplayedChoices = 20

// Choice is a selectable value. Description is optional and participates in
// filtering, but Search returns only Value.
type Choice struct {
	// Value is the stable text returned for this choice.
	Value string
	// Description adds human-readable search context without changing Value.
	Description string
}

// Search repeatedly filters choices by a case-insensitive substring and returns
// the selected value. Exact and sole matches return immediately; ambiguous
// matches are numbered. It returns an error when choices is empty, input closes
// before selection, or either stream fails.
func Search(reader io.Reader, writer io.Writer, subject string, choices []Choice) (string, error) {
	if len(choices) == 0 {
		return "", fmt.Errorf("no %s choices are available", subject)
	}

	scanner := bufio.NewScanner(reader)
	for {
		if _, err := fmt.Fprintf(writer, "Search %s: ", subject); err != nil {
			return "", err
		}
		if !scanner.Scan() {
			if err := scanner.Err(); err != nil {
				return "", fmt.Errorf("read %s search: %w", subject, err)
			}
			return "", errors.New("input closed before a selection was made")
		}

		query := strings.TrimSpace(scanner.Text())
		if query == "" {
			if _, err := fmt.Fprintf(writer, "Type part of the %s name.\n", subject); err != nil {
				return "", err
			}
			continue
		}

		matches := filter(choices, query)
		if len(matches) == 0 {
			if _, err := fmt.Fprintf(writer, "No %s matches %q.\n", subject, query); err != nil {
				return "", err
			}
			continue
		}
		for _, match := range matches {
			if strings.EqualFold(match.Value, query) {
				return match.Value, nil
			}
		}
		if len(matches) == 1 {
			return matches[0].Value, nil
		}

		displayed := matches
		if len(displayed) > maxDisplayedChoices {
			displayed = displayed[:maxDisplayedChoices]
		}
		for index, choice := range displayed {
			if _, err := fmt.Fprintf(writer, "  %2d. %s", index+1, choice.Value); err != nil {
				return "", err
			}
			if choice.Description != "" {
				if _, err := fmt.Fprintf(writer, " — %s", choice.Description); err != nil {
					return "", err
				}
			}
			if _, err := fmt.Fprintln(writer); err != nil {
				return "", err
			}
		}
		if len(matches) > len(displayed) {
			if _, err := fmt.Fprintf(writer, "  … %d more; narrow the search to see them.\n", len(matches)-len(displayed)); err != nil {
				return "", err
			}
		}
		if _, err := fmt.Fprintf(writer, "Select 1-%d (or press Enter to search again): ", len(displayed)); err != nil {
			return "", err
		}
		if !scanner.Scan() {
			if err := scanner.Err(); err != nil {
				return "", fmt.Errorf("read %s selection: %w", subject, err)
			}
			return "", errors.New("input closed before a selection was made")
		}
		selection := strings.TrimSpace(scanner.Text())
		if number, err := strconv.Atoi(selection); err == nil && number >= 1 && number <= len(displayed) {
			return displayed[number-1].Value, nil
		}
		if selection != "" {
			queryMatches := filter(choices, selection)
			for _, match := range queryMatches {
				if strings.EqualFold(match.Value, selection) {
					return match.Value, nil
				}
			}
		}
		if _, err := fmt.Fprintln(writer, "That selection is not valid."); err != nil {
			return "", err
		}
	}
}

func filter(choices []Choice, query string) []Choice {
	query = strings.ToLower(query)
	matches := make([]Choice, 0, len(choices))
	for _, choice := range choices {
		if strings.Contains(strings.ToLower(choice.Value+" "+choice.Description), query) {
			matches = append(matches, choice)
		}
	}
	return matches
}
