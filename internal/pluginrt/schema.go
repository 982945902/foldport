package pluginrt

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

type valueSchema = jsonschema.Schema

type embeddedResources struct{}

func (embeddedResources) Load(uri string) (any, error) {
	return nil, fmt.Errorf("schema resource %s must be embedded in the declaration", uri)
}

func compileSchema(raw json.RawMessage) (*valueSchema, error) {
	const uri = "https://foldport.invalid/declaration.json"
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	compiler := jsonschema.NewCompiler()
	compiler.UseLoader(embeddedResources{})
	if err := compiler.AddResource(uri, value); err != nil {
		return nil, err
	}
	return compiler.Compile(uri)
}

func validateJSON(schema *valueSchema, raw json.RawMessage) error {
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	return schema.Validate(value)
}

// InvokeTool checks the same schema advertised to the client before dispatching.
func (p *Profile) InvokeTool(ctx context.Context, call *Call, t Tool, args json.RawMessage) (json.RawMessage, error) {
	schema := p.validators[t.Name]
	if schema == nil {
		return nil, fmt.Errorf("unknown tool %q", t.Name)
	}
	if err := validateJSON(schema, args); err != nil {
		return nil, &ToolInputError{Code: "invalid_arguments", Message: fmt.Sprintf("invalid arguments for %s: %v", t.Name, err),
			Recovery: &ToolRecovery{Action: "check_tool_schema", Tool: t.Name}}
	}
	return p.Invoke(ctx, call, t.Target, args, nil)
}
