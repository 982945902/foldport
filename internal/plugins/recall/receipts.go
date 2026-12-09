package recall

import "foldport/internal/archive"

func archiveReadRef(value any) string {
	var ref, original, source string
	switch hit := value.(type) {
	case archive.Hit:
		ref, original, source = hit.Ref, hit.OriginalRef, hit.Source
	case archive.RefHit:
		return archiveReadRef(hit.Hit)
	case archive.ContextHit:
		ref, original, source = hit.Ref, hit.OriginalRef, hit.Source
	case archive.FoldRecord:
		ref, original, source = hit.Ref, hit.OriginalRef, hit.Source
	}
	if original != "" {
		return original
	}
	if source == "summary_only" || source == "imported" {
		return ""
	}
	return ref
}

func archiveRefs[T any](refs []string, hits []T) []string {
	for _, hit := range hits {
		if ref := archiveReadRef(hit); ref != "" {
			refs = append(refs, ref)
		}
	}
	return refs
}

func archiveResultRefs(value any) []string {
	switch value := value.(type) {
	case []archive.Hit:
		return archiveRefs(nil, value)
	case []archive.RefHit:
		return archiveRefs(nil, value)
	case []archive.ContextHit:
		return archiveRefs(nil, value)
	case archive.FoldPage:
		return archiveRefs(nil, value.Folds)
	case pageResult:
		return []string{value.Ref}
	case batchResult:
		var refs []string
		for _, item := range value.Results {
			if item.Page != nil {
				refs = append(refs, item.Page.Ref)
			}
			refs = append(refs, item.refs...)
		}
		return refs
	default:
		return nil
	}
}
