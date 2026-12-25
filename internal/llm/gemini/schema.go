package gemini

// reportSchema is the report contract (docs/design.md) in the OpenAPI
// subset Gemini's responseSchema accepts. It constrains the shape and the
// enums so fewer answers need a repair. It cannot express the rules that
// depend on the evidence (cited IDs exist, HIGH cites the origin, the
// origin is a requested service); investigation.Validate checks those for
// every provider.
var reportSchema = obj(map[string]any{
	"verdict": enum("ROOT_CAUSE_IDENTIFIED", "INSUFFICIENT_EVIDENCE", "NO_FAILURE_DETECTED"),
	"summary": str(),
	"hypotheses": arr(obj(map[string]any{
		"rank":               map[string]any{"type": "INTEGER"},
		"title":              str(),
		"originatingService": str(),
		"confidence":         enum("HIGH", "MEDIUM", "LOW"),
		"reasoning":          str(),
		"evidenceIds":        arr(str()),
	}, "rank", "title", "originatingService", "confidence", "reasoning", "evidenceIds")),
	"timeline": arr(obj(map[string]any{
		"logId":       str(),
		"description": str(),
	}, "logId", "description")),
	"affectedServices": arr(str()),
	"remediation":      arr(str()),
	"uncertainties":    arr(str()),
}, "verdict", "summary", "hypotheses", "timeline", "affectedServices", "remediation", "uncertainties")

func str() map[string]any { return map[string]any{"type": "STRING"} }

func enum(values ...string) map[string]any {
	return map[string]any{"type": "STRING", "enum": values}
}

func arr(items map[string]any) map[string]any {
	return map[string]any{"type": "ARRAY", "items": items}
}

// obj keeps the properties in the order given (propertyOrdering), so the
// model writes verdict and summary before the details, as the contract
// reads.
func obj(props map[string]any, order ...string) map[string]any {
	return map[string]any{
		"type":             "OBJECT",
		"properties":       props,
		"required":         order,
		"propertyOrdering": order,
	}
}
