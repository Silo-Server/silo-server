package catalog

import (
	"slices"
	"strings"
)

// inFormatOf is the filter for a read that keeps to items of types. Types with
// books and only one of audiobook and ebook, as MediaScopeItemTypes gives for the
// scopes audiobook and ebook, mean the books with an edition in that format. The
// viewer must be allowed to see that edition, and not just another one of the
// book, so the other format is left out of what a book is judged by.
func (f AccessFilter) inFormatOf(types []string) AccessFilter {
	if rowsJudgedAmong(types, f) == everyRow || !slices.Contains(types, bookItemType) {
		return f
	}
	for i, format := range editionItemTypes {
		if slices.Contains(types, format) && !slices.Contains(types, editionItemTypes[1-i]) {
			f = f.withoutType(editionItemTypes[1-i])
		}
	}
	return f
}

// InBookFormat is f for the page of a library that lists only the books with an edition
// in format, audiobook or ebook, as if the library held nothing else; "" is f. What the
// viewer did with the other editions of a book still counts, as it does in a library that
// hides them.
func (f AccessFilter) InBookFormat(format string) AccessFilter {
	i := slices.Index(editionItemTypes, format)
	if i < 0 {
		return f
	}
	narrowed := f.withoutType(editionItemTypes[1-i])
	narrowed.BookFormat = format
	if f.Viewer == nil {
		narrowed.Viewer = &f
	}
	return narrowed
}

func (f AccessFilter) withoutType(itemType string) AccessFilter {
	if !slices.Contains(f.ExcludedMediaTypes, itemType) {
		f.ExcludedMediaTypes = append(slices.Clone(f.ExcludedMediaTypes), itemType)
	}
	return f
}

// bookTypeOf returns the value of a type rule that names books by format:
// audiobook, ebook, or book for either.
func bookTypeOf(value any) (string, bool) {
	text, _ := value.(string)
	text = strings.ToLower(strings.TrimSpace(text))
	return text, text == bookItemType || slices.Contains(editionItemTypes, text)
}

// bookTypeRules counts the rules that tell books by their format.
func (q QueryDefinition) bookTypeRules() (count int) {
	for _, group := range q.Groups {
		for _, rule := range group.Rules {
			if _, named := bookTypeOf(rule.Value); named && rule.Field == "type" {
				count++
			}
		}
	}
	return count
}

// scopedByType is the definition with a media scope in place of a rule that every
// match must be a book of some format, as in a stored smart collection. The scope
// means the same, and PostgreSQL reads a scope by an index. ok is false when def
// has a scope or no such rule, or when a rule beside it does not go with the
// scope.
//
// The scope of one format also keeps the rules on files and length to it. Beside a
// second rule about formats, neither can be the scope: the matches are books, and
// each rule is its own test.
func (q QueryDefinition) scopedByType() (scoped QueryDefinition, ok bool) {
	all := func(match string) bool { return match == "" || match == "all" }
	if q.MediaScope != "" || !all(q.Match) && len(q.Groups) > 1 {
		return q, false
	}
	for g, group := range q.Groups {
		if !all(group.Match) && len(group.Rules) > 1 {
			continue
		}
		for r, rule := range group.Rules {
			format, named := bookTypeOf(rule.Value)
			if rule.Field != "type" || rule.Op != queryOpIs || !named {
				continue
			}
			scoped = q
			if q.bookTypeRules() > 1 {
				scoped.MediaScope = bookItemType
				return scoped, scoped.Validate() == nil
			}
			scoped.MediaScope = format
			scoped.Groups = slices.Clone(q.Groups)
			scoped.Groups[g].Rules = slices.Delete(slices.Clone(group.Rules), r, r+1)
			return scoped, scoped.Validate() == nil
		}
	}
	return q, false
}
