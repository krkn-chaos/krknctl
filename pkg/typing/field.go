package typing

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/krkn-chaos/krknctl/pkg/utils"
)

const MaxFileSize int64 = 10_485_760

// InputField represents a single field in a scenario input schema.
// Fields can represent user input (string, number, boolean, enum, file)
// or metadata for organizing fields into logical groups (group type).
type InputField struct {
	Name              *string `json:"name"`
	ShortDescription  *string `json:"short_description,omitempty"`
	Description       *string `json:"description,omitempty"`
	Variable          *string `json:"variable"`
	Type              Type    `json:"type"`
	Default           *string `json:"default,omitempty"`
	Validator         *string `json:"validator,omitempty"`
	ValidationMessage *string `json:"validation_message,omitempty"`
	Separator         *string `json:"separator,omitempty"`
	AllowedValues     *string `json:"allowed_values,omitempty"`
	Required          bool    `json:"required,omitempty"`
	MountPath         *string `json:"mount_path,omitempty"`
	Requires          *string `json:"requires,omitempty"`
	MutuallyExcludes  *string `json:"mutually_excludes,omitempty"`
	Secret            bool    `json:"secret,omitempty"`
	// ClusterObject describes cluster suggestions for this field.
	ClusterObject *ClusterObjectMetadata `json:"cluster_object,omitempty"`
	// Group specifies the logical grouping for this field.
	// Fields with the same Group value are related and should be presented together.
	// When Type is "group", this field IS a group definition containing metadata;
	// otherwise, this field references which group it belongs to.
	Group *string `json:"group,omitempty"`
}

// ClusterObjectMetadata describes the cluster resource to suggest and how to
// query and serialize selected values. Variable properties name other input
// variables in the same schema.
type ClusterObjectMetadata struct {
	// Source identifies the resource or selector, such as namespace_name,
	// pod_name, object_name, object_label_selector, or pod_container_name.
	Source string `json:"source"`
	// KindVariable selects the resource kind for object_name and object_label_selector.
	KindVariable *string `json:"kind_variable,omitempty"`
	// NamespaceVariable scopes namespaced lookups; consumers use NAMESPACE when omitted.
	NamespaceVariable *string `json:"namespace_variable,omitempty"`
	// ParentVariable limits container suggestions to pods selected in another field.
	ParentVariable *string `json:"parent_variable,omitempty"`
	// Format serializes selections as single (default), comma, list (JSON),
	// bracket_list (for example, [pod-a,pod-b]), or brace_map.
	Format *string `json:"format,omitempty"`
}

type alias InputField

func (f *InputField) MarshalJSON() ([]byte, error) {
	return json.Marshal(&struct {
		*alias
		Type     string `json:"type"`
		Required string `json:"required,omitempty"`
		Secret   string `json:"secret,omitempty"` // #nosec G117 -- metadata flag, not a hardcoded secret
	}{
		alias:    (*alias)(f),
		Type:     f.Type.String(),
		Required: strconv.FormatBool(f.Required),
		Secret:   strconv.FormatBool(f.Secret),
	})
}

func (f *InputField) UnmarshalJSON(data []byte) error {
	aux := &struct {
		*alias
		Name          *string         `json:"name"`
		Type          *string         `json:"type"`
		Variable      *string         `json:"variable"`
		Required      *string         `json:"required"`
		Secret        *string         `json:"secret"` // #nosec G117 -- metadata flag, not a hardcoded secret
		ClusterObject json.RawMessage `json:"cluster_object"`
	}{alias: (*alias)(f)}

	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	f.ClusterObject = nil
	if value := aux.ClusterObject; len(value) > 0 && !bytes.Equal(value, []byte("null")) {
		if value[0] == '"' {
			// Published image labels may still use the string and top-level options.
			var source string
			if err := json.Unmarshal(value, &source); err != nil {
				return err
			}
			var legacy struct {
				KindVariable      *string `json:"cluster_object_kind_variable"`
				NamespaceVariable *string `json:"cluster_object_namespace_variable"`
				ParentVariable    *string `json:"cluster_object_parent_variable"`
				Format            *string `json:"cluster_object_format"`
			}
			if err := json.Unmarshal(data, &legacy); err != nil {
				return err
			}
			f.ClusterObject = &ClusterObjectMetadata{
				Source: source, KindVariable: legacy.KindVariable, NamespaceVariable: legacy.NamespaceVariable,
				ParentVariable: legacy.ParentVariable, Format: legacy.Format,
			}
		} else {
			var metadata ClusterObjectMetadata
			if err := json.Unmarshal(value, &metadata); err != nil {
				return err
			}
			f.ClusterObject = &metadata
		}
	}
	temp := make(map[string]string)
	for _, key := range []string{"type", "variable", "name", "required", "secret", "group"} {
		if value, ok := raw[key]; ok {
			var decoded string
			if err := json.Unmarshal(value, &decoded); err != nil {
				return err
			}
			temp[key] = decoded
		}
	}

	// REQUIRED VALUES ARE DESERIALIZED MANUALLY
	// InputField Type parsing
	if fieldType, ok := temp["type"]; ok {
		f.Type = ToType(fieldType)
		if f.Type == Unknown {
			return errors.New("unknown field type: " + fieldType)
		}
	} else {
		return errors.New("`type` key not found")
	}
	if f.ClusterObject != nil {
		if strings.TrimSpace(f.ClusterObject.Source) == "" {
			return errors.New("`cluster_object.source` is required")
		}
		if f.ClusterObject.Format != nil {
			switch *f.ClusterObject.Format {
			case "single", "comma", "list", "bracket_list", "brace_map":
			default:
				return fmt.Errorf("unknown cluster_object format: %s", *f.ClusterObject.Format)
			}
		}
	}

	// Group fields are metadata-only and do not require variable or name
	if f.Type == Group {
		if fieldProperty, ok := temp["variable"]; ok {
			f.Variable = &fieldProperty
		}
		if fieldProperty, ok := temp["name"]; ok {
			f.Name = &fieldProperty
		}
		return nil
	}

	// variable must be always present since represents
	// the envvar to be exported in the scenario_orchestrator
	if fieldProperty, ok := temp["variable"]; ok {
		f.Variable = &fieldProperty
	} else {
		return errors.New("`variable` key not found")
	}

	if fieldProperty, ok := temp["name"]; ok {
		f.Name = &fieldProperty
	} else {
		return errors.New("`name` key not found")
	}

	if fieldProperty, ok := temp["required"]; ok {
		required, err := strconv.ParseBool(fieldProperty)
		if err != nil {
			return err
		}
		f.Required = required
	} else {
		f.Required = false
	}

	if fieldProperty, ok := temp["secret"]; ok {
		secret, err := strconv.ParseBool(fieldProperty)
		if err != nil {
			return err
		}
		f.Secret = secret
	} else {
		f.Secret = false
	}

	if fieldProperty, ok := temp["group"]; ok {
		f.Group = &fieldProperty
	}

	return nil
}

func (f *InputField) Validate(value *string) (*string, error) {
	return f.validate(value, true)
}

func (f *InputField) validate(value *string, validateDefault bool) (*string, error) {
	var deferErr error
	// if string value is nil, the default value is nil and the field is required the field is not valid
	if value == nil && f.Default == nil && f.Required && f.Type == String {
		return nil, errors.New("`" + f.Type.String() + " can be blank, but not null without a default if required")
	}
	// if any other type value is nil or empty, the default value is nil or empty and the field is required the field is not valid
	if (value == nil || *value == "") && (f.Default == nil || *f.Default == "") && f.Required && f.Type != String {
		return nil, fmt.Errorf("field `%s` doesn't have a `default` and cannot be nil or empty for type `%s`", *f.Name, f.Type)
	}

	var selectedValue *string
	// if the default value is not nil
	if f.Default != nil && // if the default value is not nil
		// if the default value is not nil, the value is nil or emtpy and the type is NOT string,
		(((value == nil || *value == "") && f.Type != String) ||
			// or the value is nil and the type is string
			(value == nil && f.Type == String)) {
		selectedValue = f.Default
		// recursive call to validate default value
		// to avoid schema development errors

		// the default value is validated recursively (only once to prevent stack overflow)
		if validateDefault {
			if _, err := f.validate(selectedValue, false); err != nil {
				return nil, errors.New("schema validation error on default value: " + err.Error())
			}
		}
	} else {
		selectedValue = value

	}

	if selectedValue != nil {
		switch f.Type {
		case String:
			if f.Validator != nil {
				match, err := regexp.MatchString(*f.Validator, *selectedValue)
				if err != nil {
					return nil, err
				}
				if !match {
					if f.ValidationMessage != nil {
						return nil, errors.New(*f.ValidationMessage)
					} else {
						return nil, errors.New("`value`: '" + *selectedValue + "' does not match `validator`: '" + *f.Validator + "'")
					}

				}
			}
		case Number:
			if !IsNumber(*selectedValue) {
				return nil, errors.New("`value`: '" + *selectedValue + "' is not a number")
			}
		case Boolean:
			if !IsBoolean(*selectedValue) {
				return nil, errors.New("`value`: '" + *selectedValue + "' is not a boolean")
			}
		case Enum:
			defaultSeparator := ","
			var separator *string
			if f.Separator == nil {
				separator = &defaultSeparator
			} else {
				separator = f.Separator
			}
			if f.AllowedValues == nil {
				return nil, errors.New("invalid schema: `allowed_values` is required for enum type")
			}
			if !IsEnum(*selectedValue, *separator, *f.AllowedValues) {
				return nil, errors.New("`value`: '" + *selectedValue + "' is not in: '" + *f.AllowedValues + "' separated by: '" + *separator + "'")
			}
		case FileBase64:
			if IsFile(*selectedValue) {
				fileInfo, err := os.Stat(*selectedValue)
				if err != nil {
					return nil, err
				}
				if fileInfo.Size() > MaxFileSize {
					return nil, fmt.Errorf("`%s` exceeds %d bytes", *selectedValue, MaxFileSize)
				}
				file, err := os.Open(*selectedValue)
				if err != nil {
					return nil, err
				}

				defer func() {
					deferErr = file.Close()
				}()

				var buffer bytes.Buffer
				encoder := base64.NewEncoder(base64.StdEncoding, &buffer)
				defer encoder.Close()
				_, err = io.Copy(encoder, file)
				if err != nil {
					return nil, err
				}
				if err := encoder.Close(); err != nil {
					return nil, err
				}
				encodedData := buffer.String()
				return &encodedData, nil
			} else {
				return nil, errors.New("file `" + *selectedValue + "` is not a file or is not accessible")
			}
		case File:
			// A file field may declare an in-container path as its default
			// (for example the Prometheus alert profile). The schema-default
			// check must run before the local-file check: when the default is
			// validated (recursively, or because no value was supplied), a
			// host file that happens to exist at the same relative path must
			// not be mistaken for an explicitly supplied local file, since
			// that would bind-mount a file the user never chose and make the
			// behavior depend on the CLI working directory.
			if f.Default != nil && selectedValue == f.Default {
				// Schema default: an in-container path, pass it through
				// unchanged and mount nothing. Compare the value's origin, not
				// its text, so an explicitly supplied host file with the same
				// path can still be mounted.
			} else {
				expandedValue, err := utils.ExpandFolder(*selectedValue, nil)
				if err != nil {
					return nil, err
				}
				if IsFile(*expandedValue) {
					// An explicit local file is bind-mounted; the variable receives
					// the in-container mount path.
					if f.MountPath == nil || *f.MountPath == "" {
						return nil, errors.New("mount path not set in schema")
					}
					selectedValue = expandedValue
				} else if f.Default == nil || *selectedValue != *f.Default {
					return nil, errors.New("file `" + *selectedValue + "` is not a file or is not accessible")
				}
			}
		case Group:
			// Group is a special metadata type used to define field grouping information.
			// Unlike other types that validate user input, Group fields store metadata
			// describing a collection of related fields (e.g., title, short description,
			// long description, icons, etc.). This metadata is consumed by frontend
			// applications to organize and present fields with rich UI grouping.
			//
			// Since Group fields contain metadata rather than user input, any string
			// value is considered valid. No format validation or constraints are applied.
			return selectedValue, nil
		default:
			return nil, errors.New("impossible to validate object")
		}
	}
	return selectedValue, deferErr
}

// GroupFieldsByGroup organizes a slice of InputFields into a map keyed by group name.
// Fields without a group are placed under the empty string key.
func GroupFieldsByGroup(fields []InputField) map[string][]InputField {
	groups := make(map[string][]InputField)
	for _, field := range fields {
		group := ""
		if field.Group != nil {
			group = *field.Group
		}
		groups[group] = append(groups[group], field)
	}
	return groups
}
