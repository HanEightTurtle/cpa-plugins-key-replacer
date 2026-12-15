package main

import (
	"slices"
	"strings"
)

// Each edge of the radix tree holds a whole common prefix. Even a long
// single keyword takes one node. A terminal node can also have children.
type keywordNode struct {
	prefix   string
	children map[byte]*keywordNode
	rule     *compiledRule
}

type keywordMatcher struct {
	root  keywordNode
	first [256]bool
	rules []compiledRule
}

func newMatcher(rules []compiledRule) *keywordMatcher {
	if len(rules) == 0 {
		return nil
	}
	m := &keywordMatcher{rules: rules}
	for i := range rules {
		key := rules[i].request
		m.first[key[0]] = true
		m.root.insert(key, &rules[i])
	}
	return m
}

func (n *keywordNode) insert(key string, rule *compiledRule) {
	for len(key) > 0 {
		child := n.children[key[0]]
		if child == nil {
			if n.children == nil {
				n.children = make(map[byte]*keywordNode)
			}
			n.children[key[0]] = &keywordNode{prefix: key, rule: rule}
			return
		}
		common := 0
		for common < len(key) && common < len(child.prefix) && key[common] == child.prefix[common] {
			common++
		}
		if common < len(child.prefix) {
			parent := &keywordNode{prefix: child.prefix[:common]}
			child.prefix = child.prefix[common:]
			parent.children = map[byte]*keywordNode{child.prefix[0]: child}
			n.children[key[0]] = parent
			child = parent
		}
		key = key[common:]
		n = child
	}
	n.rule = rule
}

// match returns the longest complete keyword and whether the input ends
// partway through a longer one.
func (m *keywordMatcher) match(input string) (best *compiledRule, partial bool) {
	n := &m.root
	for len(input) > 0 {
		n = n.children[input[0]]
		if n == nil {
			return best, false
		}
		if !strings.HasPrefix(input, n.prefix) {
			return best, strings.HasPrefix(n.prefix, input)
		}
		input = input[len(n.prefix):]
		if n.rule != nil {
			best = n.rule
		}
	}
	return best, len(n.children) > 0
}

func (m *keywordMatcher) size() int {
	if m == nil {
		return 0
	}
	return len(m.rules)
}

func (m *keywordMatcher) sameRules(other *keywordMatcher) bool {
	return m == other || m != nil && other != nil && slices.Equal(m.rules, other.rules)
}

func (m *keywordMatcher) inherit(parent *keywordMatcher) *keywordMatcher {
	if parent == nil {
		return m
	}
	if m == nil || m == parent {
		return parent
	}
	// Both matchers use unique aliases from the same configuration snapshot.
	var added []compiledRule
	for _, rule := range m.rules {
		existing, _ := parent.match(rule.request)
		if existing == nil || existing.request != rule.request {
			added = append(added, rule)
		}
	}
	if len(added) == 0 {
		return parent
	}
	return newMatcher(append(added, parent.rules...))
}

func (m *keywordMatcher) replace(text string, hit func(compiledRule)) string {
	out, _ := m.replaceDelta("", text, hit, false)
	return out
}

// prior has already been delivered. A cross-chunk match is reversible
// only if those delivered bytes are also the start of its replacement.
// Never hold output hostage to a final callback which CPA cannot provide.
func (m *keywordMatcher) replaceDelta(prior, text string, hit func(compiledRule), trackTail bool) (string, string) {
	return m.scanDelta(prior, text, hit, trackTail, nil)
}

type deltaObserver struct {
	// Only preview calls can stop a scan, to bound output amplification.
	accept         func(compiledRule, int, int, int) bool
	prefixConflict bool
}

func (m *keywordMatcher) scanDelta(prior, text string, hit func(compiledRule), trackTail bool, observer *deltaObserver) (string, string) {
	if m == nil {
		return text, ""
	}
	input := prior + text
	start := len(prior)
	last, tail := start, len(input)
	var out strings.Builder
	for pos := 0; pos < len(input); {
		if !m.first[input[pos]] {
			pos++
			continue
		}
		rule, partial := m.match(input[pos:])
		if trackTail && partial && pos < tail {
			tail = pos
		}
		emitted := max(0, start-pos)
		if rule == nil || len(rule.request) <= emitted {
			pos++
			continue
		}
		if !strings.HasPrefix(rule.upstream, input[pos:pos+emitted]) {
			if observer != nil {
				observer.prefixConflict = true
			}
			pos++
			continue
		}
		if observer != nil && observer.accept != nil && !observer.accept(*rule, pos-start, out.Len()+max(pos, start)-last, emitted) {
			return text, ""
		}
		out.WriteString(input[last:max(pos, start)])
		out.WriteString(rule.upstream[emitted:])
		if hit != nil {
			hit(*rule)
		}
		pos += len(rule.request)
		last, tail = pos, len(input)
	}
	if last > start {
		out.WriteString(input[last:])
		text = out.String()
	}
	return text, input[tail:]
}
