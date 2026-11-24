// Copyright 2026 Hanzo AI, Inc.
// SPDX-License-Identifier: MIT OR Apache-2.0

package zip

import (
	"maps"
	"net/http"
	"net/url"
	"sort"
	"strings"

	fiber "github.com/zap-proto/fiber/v3"
	"zap-proto.io/zip/internal/jsonenc"
)

// SpecFilter selects a subset of an OpenAPI document served from [SpecPath].
// All non-empty filters combine with AND.
type SpecFilter struct {
	// Path matches exact paths or segment-boundary prefixes (e.g. "/v1/frame"
	// matches "/v1/frame" and "/v1/frame/generations", not "/v1/framework").
	Path string
	// Tag matches operations carrying this tag (case-insensitive).
	Tag string
	// Operation matches a single operation by exact operationId.
	Operation string
}

// Empty reports whether no filter criterion was provided.
func (f SpecFilter) Empty() bool {
	return f.Path == "" && f.Tag == "" && f.Operation == ""
}

// SliceOpenAPI returns a pruned copy of spec containing only paths/operations
// matching filter and the transitive closure of #/components/schemas/* they
// reference, together with the count of matched operations.
//
// The input spec is never mutated.
func SliceOpenAPI(spec map[string]any, filter SpecFilter) (map[string]any, int) {
	if filter.Empty() {
		return spec, countSpecOps(spec)
	}
	pathPrefix := normFilterPath(filter.Path)
	tagLower := strings.ToLower(strings.TrimSpace(filter.Tag))
	opID := strings.TrimSpace(filter.Operation)

	rawPaths := specPaths(spec)
	keptPaths := map[string]any{}
	keptTags := map[string]bool{}
	matched := 0

	for p, item := range rawPaths {
		if pathPrefix != "" && !matchesPathPrefix(p, pathPrefix) {
			continue
		}
		keptItem := map[string]any{}
		for method, rawOp := range item {
			if !isHTTPMethodKey(method) {
				continue
			}
			op, ok := rawOp.(map[string]any)
			if !ok {
				continue
			}
			if opID != "" {
				gotID, _ := op["operationId"].(string)
				if gotID != opID {
					continue
				}
			}
			if tagLower != "" && !opHasTag(op, tagLower) {
				continue
			}
			keptItem[method] = op
			matched++
			for _, t := range opTags(op) {
				keptTags[strings.ToLower(t)] = true
			}
		}
		if len(keptItem) > 0 {
			// Carry path-level parameters/summary/description if present.
			for _, meta := range []string{"parameters", "summary", "description"} {
				if v, ok := item[meta]; ok {
					keptItem[meta] = v
				}
			}
			keptPaths[p] = keptItem
		}
	}

	out := make(map[string]any, len(spec))
	maps.Copy(out, spec)
	out["paths"] = keptPaths

	if rawTags := specTags(spec); rawTags != nil {
		filteredTags := make([]map[string]any, 0, len(rawTags))
		for _, tm := range rawTags {
			name, _ := tm["name"].(string)
			if keptTags[strings.ToLower(name)] {
				filteredTags = append(filteredTags, tm)
			}
		}
		if len(filteredTags) > 0 {
			out["tags"] = filteredTags
		} else {
			delete(out, "tags")
		}
	}

	if comps, ok := spec["components"].(map[string]any); ok {
		if schemas, ok := comps["schemas"].(map[string]any); ok {
			needed := collectSchemaRefs(keptPaths, schemas)
			keptSchemas := make(map[string]any, len(needed))
			for name := range needed {
				if def, ok := schemas[name]; ok {
					keptSchemas[name] = def
				}
			}
			newComps := make(map[string]any, len(comps))
			maps.Copy(newComps, comps)
			if len(keptSchemas) > 0 {
				newComps["schemas"] = keptSchemas
			} else {
				delete(newComps, "schemas")
			}
			if len(newComps) > 0 {
				out["components"] = newComps
			} else {
				delete(out, "components")
			}
		}
	}

	return out, matched
}

func normFilterPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}
	return p
}

func matchesPathPrefix(path, prefix string) bool {
	if prefix == "/" {
		return true
	}
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

func isHTTPMethodKey(m string) bool {
	switch strings.ToLower(m) {
	case "get", "post", "put", "patch", "delete", "head", "options", "trace":
		return true
	}
	return false
}

func opTags(op map[string]any) []string {
	switch v := op["tags"].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, elem := range v {
			if s, ok := elem.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func opHasTag(op map[string]any, wantLower string) bool {
	for _, t := range opTags(op) {
		if strings.ToLower(t) == wantLower {
			return true
		}
	}
	return false
}

func specPaths(spec map[string]any) map[string]map[string]any {
	switch p := spec["paths"].(type) {
	case map[string]map[string]any:
		return p
	case map[string]any:
		out := make(map[string]map[string]any, len(p))
		for k, v := range p {
			if m, ok := v.(map[string]any); ok {
				out[k] = m
			}
		}
		return out
	}
	return nil
}

func specTags(spec map[string]any) []map[string]any {
	switch t := spec["tags"].(type) {
	case []map[string]any:
		return t
	case []any:
		out := make([]map[string]any, 0, len(t))
		for _, elem := range t {
			if m, ok := elem.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

func countSpecOps(spec map[string]any) int {
	n := 0
	for _, item := range specPaths(spec) {
		for k := range item {
			if isHTTPMethodKey(k) {
				n++
			}
		}
	}
	return n
}

// collectSchemaRefs walks keptPaths and transitively follows every
// "#/components/schemas/<name>" $ref into schemas until fixed point.
func collectSchemaRefs(keptPaths map[string]any, schemas map[string]any) map[string]bool {
	needed := map[string]bool{}
	var queue []string
	enqueue := func(name string) {
		if name == "" || needed[name] {
			return
		}
		if _, ok := schemas[name]; !ok {
			return
		}
		needed[name] = true
		queue = append(queue, name)
	}
	var scan func(v any)
	scan = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if ref, ok := x["$ref"].(string); ok && strings.HasPrefix(ref, specDefs) {
				enqueue(strings.TrimPrefix(ref, specDefs))
			}
			for _, child := range x {
				scan(child)
			}
		case map[string]map[string]any:
			for _, child := range x {
				scan(child)
			}
		case []map[string]any:
			for _, child := range x {
				scan(child)
			}
		case []any:
			for _, child := range x {
				scan(child)
			}
		}
	}
	scan(keptPaths)
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		scan(schemas[name])
	}
	return needed
}

// discoverOp is the compact operation summary returned in subtree indexes and
// actionable 404/405 problem details.
type discoverOp struct {
	OperationID string `json:"operationId"`
	Method      string `json:"method"`
	Href        string `json:"href"`
	Summary     string `json:"summary,omitempty"`
}

// discoverIndex holds the precomputed operation index for one generation, built
// once at materialise time and read lock-free on discovery / 404 / 405 paths.
type discoverIndex struct {
	// byPrefix maps a clean namespace prefix (e.g. "/v1/frame") to all typed ops
	// under that prefix (exact or descendants), sorted by (href, method).
	byPrefix map[string][]discoverOp
	// byExact maps a normalised concrete/template path (e.g. "/v1/frame/generations")
	// to the typed ops registered at that exact path.
	byExact map[string][]discoverOp
	// prefixes is the sorted list of available top-level discovery prefixes.
	prefixes []string
	// tags is the sorted list of available tags across typed ops.
	tags []string
}

func buildDiscoverIndex(occ []occurrence) *discoverIndex {
	ops := composeOps(occ)
	if len(ops) == 0 {
		return nil
	}
	idx := &discoverIndex{
		byPrefix: map[string][]discoverOp{},
		byExact:  map[string][]discoverOp{},
	}
	tagSet := map[string]bool{}
	prefixSet := map[string]bool{}

	for _, op := range ops {
		href := Template(op.Path)
		entry := discoverOp{
			OperationID: op.OperationID,
			Method:      op.Method,
			Href:        href,
			Summary:     op.Summary,
		}
		exact := normFilterPath(href)
		idx.byExact[exact] = append(idx.byExact[exact], entry)

		for _, t := range op.Tags {
			if t != "" {
				tagSet[t] = true
			}
		}

		for _, pref := range staticAncestors(href) {
			idx.byPrefix[pref] = append(idx.byPrefix[pref], entry)
			prefixSet[pref] = true
		}
	}

	sortOps := func(list []discoverOp) {
		sort.Slice(list, func(i, j int) bool {
			if list[i].Href != list[j].Href {
				return list[i].Href < list[j].Href
			}
			return list[i].Method < list[j].Method
		})
	}
	for k := range idx.byPrefix {
		sortOps(idx.byPrefix[k])
	}
	for k := range idx.byExact {
		sortOps(idx.byExact[k])
	}
	for p := range prefixSet {
		idx.prefixes = append(idx.prefixes, p)
	}
	sort.Strings(idx.prefixes)
	for t := range tagSet {
		idx.tags = append(idx.tags, t)
	}
	sort.Strings(idx.tags)
	return idx
}

// staticAncestors returns every static (non-parameter) path prefix of href,
// excluding "/" and excluding the full path itself when href has only static
// segments — wait: we INCLUDE the full static path in byPrefix ONLY if it has
// descendant ops or exact ops; staticAncestors yields every non-param prefix
// up to the first parameter segment, so "/v1/frame/generations" produces
// ["/v1", "/v1/frame", "/v1/frame/generations"].
func staticAncestors(href string) []string {
	parts := strings.Split(strings.Trim(href, "/"), "/")
	var out []string
	var cur strings.Builder
	for _, seg := range parts {
		if seg == "" || strings.HasPrefix(seg, "{") || strings.HasPrefix(seg, ":") || seg == "*" || seg == "+" {
			break
		}
		cur.WriteByte('/')
		cur.WriteString(seg)
		out = append(out, cur.String())
	}
	return out
}

// hintFor returns the most specific matching prefix and its operations for a
// failed router lookup (404 or 405). Returns ("", nil) if no typed op is near
// path.
func (d *discoverIndex) hintFor(status int, reqPath string) (string, []discoverOp) {
	if d == nil {
		return "", nil
	}
	p := normFilterPath(reqPath)
	if p == "" || p == "/" {
		return "", nil
	}
	if status == http.StatusMethodNotAllowed {
		if ops := d.byPrefix[p]; len(ops) > 0 {
			return p, ops
		}
		if ops := d.byExact[p]; len(ops) > 0 {
			return p, ops
		}
	}
	// Walk upward segment by segment to find the tightest prefix carrying typed ops
	// (stopping before bare "/v1" when there is a deeper match; never walking to "/").
	cur := p
	for cur != "" && cur != "/" {
		if ops := d.byPrefix[cur]; len(ops) > 0 {
			// Avoid dumping the entire /v1 API on a totally unrelated 404 like /v1/nonexistent;
			// only return /v1 if the caller literally asked for /v1.
			if cur == "/"+defaultVersion && p != cur {
				return "", nil
			}
			return cur, ops
		}
		i := strings.LastIndexByte(cur, '/')
		if i <= 0 {
			break
		}
		cur = cur[:i]
	}
	return "", nil
}

// subtreeIndexPayload builds the JSON document returned by auto-installed
// GET <prefix> subtree discovery routes.
func subtreeIndexPayload(prefix string, ops []discoverOp) map[string]any {
	name := strings.TrimPrefix(prefix, "/")
	if i := strings.LastIndexByte(prefix, '/'); i >= 0 && i+1 < len(prefix) {
		name = prefix[i+1:]
	}
	links := map[string]string{
		"self":        prefix,
		"describedby": SpecPath + "?path=" + url.QueryEscape(prefix),
	}
	if i := strings.LastIndexByte(prefix, '/'); i > 0 {
		links["up"] = prefix[:i]
	}
	return map[string]any{
		"name":       name,
		"prefix":     prefix,
		"operations": ops,
		"_links":     links,
	}
}

// installDiscoveryRoutes mounts auto-generated GET subtree index routes for
// every namespace prefix (such as /v1/frame) that has typed child operations
// beneath it and no registered route or covering wildcard of its own.
//
// Mounted via a.control so they are projections rather than declared routes and
// never shadow any handler or cause a 405 regression on an existing path.
func (a *App) installDiscoveryRoutes(occ []occurrence, idx *discoverIndex) {
	if idx == nil {
		return
	}
	// Collect every concrete path that ALREADY has any route (GET, POST, ALL, etc.),
	// every wildcard prefix (e.g. "/v1/*"), and every parameterized template
	// (e.g. "/v1/provider/:id") so we NEVER shadow a handler OR turn an existing
	// route's wrong-verb 405 or auth-gated :param handler into a 200 index.
	occupied := map[string]bool{}
	var wildcards []string
	var paramPatterns [][]string
	for _, o := range occ {
		r, ok := o.route()
		if !ok {
			continue
		}
		abs := normFilterPath(joinPath(o.ctx.prefix, r.path))
		if abs == "" {
			continue
		}
		if i := strings.IndexAny(abs, "*+"); i >= 0 {
			wc := strings.TrimRight(abs[:i], "/")
			if wc == "" {
				wc = "/"
			}
			wildcards = append(wildcards, wc)
			continue
		}
		if strings.ContainsAny(abs, ":{") {
			paramPatterns = append(paramPatterns, strings.Split(strings.Trim(abs, "/"), "/"))
		}
		occupied[abs] = true
	}

	coveredByWildcard := func(p string) bool {
		for _, wc := range wildcards {
			if wc == "/" || p == wc || strings.HasPrefix(p, wc+"/") {
				return true
			}
		}
		return false
	}

	coveredByParam := func(p string) bool {
		if len(paramPatterns) == 0 {
			return false
		}
		segs := strings.Split(strings.Trim(p, "/"), "/")
		for _, pat := range paramPatterns {
			if matchParamPattern(pat, segs) {
				return true
			}
		}
		return false
	}

	// Only mount subtree indexes on prefixes that have strictly descendant ops
	// (not bare "/v1" unless explicitly requested, wait: mount on "/v1/<seg>" and
	// deeper static prefixes with descendants, and on "/<seg>" for non-/v1 APIs).
	for _, pref := range idx.prefixes {
		if occupied[pref] || coveredByWildcard(pref) || coveredByParam(pref) {
			continue
		}
		if pref == "/"+defaultVersion {
			continue
		}
		ops := idx.byPrefix[pref]
		// Ensure at least one op is strictly beneath pref (a namespace, not a leaf).
		hasChild := false
		for _, op := range ops {
			if op.Href != pref && strings.HasPrefix(op.Href, pref+"/") {
				hasChild = true
				break
			}
		}
		if !hasChild {
			continue
		}
		payload, err := jsonenc.Marshal(subtreeIndexPayload(pref, ops))
		if err != nil {
			continue
		}
		p := pref
		a.control(fiber.MethodGet, p, func(fc fiber.Ctx) error {
			fc.Set("Content-Type", "application/json")
			fc.Set("Allow", "GET, HEAD, OPTIONS")
			return fc.Send(payload)
		})
	}
}

// matchParamPattern reports whether a parameterized route template (such as
// ["v1", "provider", ":id"]) matches a concrete static path's segments.
func matchParamPattern(pat, segs []string) bool {
	if len(pat) == len(segs) {
		for i, ps := range pat {
			if strings.HasPrefix(ps, ":") || (strings.HasPrefix(ps, "{") && strings.HasSuffix(ps, "}")) {
				continue
			}
			if ps != segs[i] {
				return false
			}
		}
		return true
	}
	// Handle trailing optional parameter (e.g. "/v1/items/:id?").
	if len(pat) == len(segs)+1 && strings.HasPrefix(pat[len(pat)-1], ":") && strings.HasSuffix(pat[len(pat)-1], "?") {
		return matchParamPattern(pat[:len(segs)], segs)
	}
	return false
}
