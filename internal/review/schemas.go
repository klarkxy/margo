package review

import "encoding/json"

const assessmentPropertyJSON = `{
      "type": "object",
      "required": ["verdict", "summary"],
      "properties": {
        "verdict": { "enum": ["approved", "needs-decision", "changes-requested"] },
        "summary": { "type": "string" },
        "direction": { "type": "string" }
      }
    }`

const findingsItemsJSON = `{
      "type": "array",
      "items": {
        "type": "object",
        "required": ["kind", "severity", "path", "start_line", "end_line", "title", "scenario", "evidence"],
        "properties": {
          "kind": { "enum": ["bug", "security", "investigate"] },
          "severity": { "enum": ["critical", "high", "medium", "low", "info"] },
          "path": { "type": "string" },
          "start_line": { "type": "integer", "minimum": 1 },
          "end_line": { "type": "integer", "minimum": 1 },
          "existing_code": { "type": "string" },
          "title": { "type": "string" },
          "scenario": { "type": "string" },
          "evidence": {
            "type": "array",
            "items": {
              "type": "object",
              "required": ["path", "start_line", "end_line", "note"],
              "properties": {
                "path": { "type": "string" },
                "start_line": { "type": "integer" },
                "end_line": { "type": "integer" },
                "note": { "type": "string" }
              }
            }
          },
          "example": { "type": "string" },
          "fix": { "type": "string" }
        }
      }
    }`

func findingsSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "required": ["findings"],
  "properties": {
    "findings": ` + findingsItemsJSON + `
  }
}`)
}

func assessedFindingsSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "required": ["findings"],
  "properties": {
    "assessment": ` + assessmentPropertyJSON + `,
    "findings": ` + findingsItemsJSON + `
  }
}`)
}

type Direction struct {
	Name      string   `json:"name"`
	Focus     string   `json:"focus"`
	Questions []string `json:"questions"`
	Files     []string `json:"files,omitempty"`
}

func directionsSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "required": ["directions"],
  "properties": {
    "assessment": ` + assessmentPropertyJSON + `,
    "directions": {
      "type": "array",
      "minItems": 1,
      "maxItems": 12,
      "items": {
        "type": "object",
        "required": ["name", "focus", "questions"],
        "properties": {
          "name": { "type": "string" },
          "focus": { "type": "string" },
          "questions": { "type": "array", "items": { "type": "string" } },
          "files": { "type": "array", "items": { "type": "string" } }
        }
      }
    }
  }
}`)
}

func rechecksSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "required": ["rechecks"],
  "properties": {
    "rechecks": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["id", "status"],
        "properties": {
          "id": { "type": "string" },
          "status": { "enum": ["resolved", "open", "unclear", "rebutted"] },
          "note": { "type": "string" },
          "evidence": {
            "type": "object",
            "required": ["path", "line"],
            "properties": {
              "path": { "type": "string" },
              "line": { "type": "integer", "minimum": 1 }
            }
          }
        }
      }
    }
  }
}`)
}
