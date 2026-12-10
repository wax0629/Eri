package tool_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/wax0629/eri/pkg/core/tool"
)

func TestRegistryValidationAndAtomicBatch(t *testing.T) {
	t.Parallel()

	var typedNil *stubTool
	var nilChan chanToolAndHook
	cases := []struct {
		name    string
		tool    tool.Tool
		wantErr error
	}{
		{"nil_interface", nil, tool.ErrInvalidTool},
		{"typed_nil_pointer", typedNil, tool.ErrInvalidTool},
		{"typed_nil_channel", nilChan, tool.ErrInvalidTool},
		{"empty_name", newStubTool("", tool.SideEffectReadOnly, ""), tool.ErrInvalidTool},
		{"leading_space", newStubTool(" read", tool.SideEffectReadOnly, ""), tool.ErrInvalidTool},
		{"relative_dot", newStubTool(".", tool.SideEffectReadOnly, ""), tool.ErrInvalidTool},
		{"relative_dotdot", newStubTool("..", tool.SideEffectReadOnly, ""), tool.ErrInvalidTool},
		{"starts_with_dash", newStubTool("-read", tool.SideEffectReadOnly, ""), tool.ErrInvalidTool},
		{"starts_with_digit", newStubTool("1tool", tool.SideEffectReadOnly, ""), tool.ErrInvalidTool},
		{"disallowed_dot", newStubTool("alpha.tool", tool.SideEffectReadOnly, ""), tool.ErrInvalidTool},
		{"disallowed_slash", newStubTool("fs/read", tool.SideEffectReadOnly, ""), tool.ErrInvalidTool},
		{"too_long_name", newStubTool(strings.Repeat("a", 65), tool.SideEffectReadOnly, ""), tool.ErrInvalidTool},
		{"invalid_side_effect", newStubTool("read", tool.SideEffect("bogus"), ""), tool.ErrInvalidTool},
		{"whitespace_only_schema", newStubTool("read", tool.SideEffectReadOnly, "   "), tool.ErrInvalidSchema},
		{"non_object_schema", newStubTool("read", tool.SideEffectReadOnly, `[1,2]`), tool.ErrInvalidSchema},
		{"malformed_json_schema", newStubTool("read", tool.SideEffectReadOnly, `{"type":`), tool.ErrInvalidSchema},
		{"trailing_garbage_schema", newStubTool("read", tool.SideEffectReadOnly, `{"type":"object"} extra`), tool.ErrInvalidSchema},
		{"invalid_utf8_schema", newStubTool("read", tool.SideEffectReadOnly, string([]byte{'{', '"', 'd', '"', ':', '"', 0xff, '"', '}'})), tool.ErrInvalidSchema},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reg := tool.NewRegistry()
			if err := reg.Register(tc.tool); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Register err = %v, want %v", err, tc.wantErr)
			}
			if reg.Len() != 0 {
				t.Fatalf("Len() = %d after rejected Register, want 0", reg.Len())
			}
		})
	}

	// Empty Register() is a no-op; intra-batch or existing duplicates leave registry unchanged.
	reg := tool.NewRegistry()
	if err := reg.Register(); err != nil {
		t.Fatalf("Register() empty error = %v", err)
	}
	if err := reg.Register(newStubTool("alpha", tool.SideEffectReadOnly, ""), newStubTool("alpha", tool.SideEffectReadOnly, "")); !errors.Is(err, tool.ErrDuplicateTool) {
		t.Fatalf("intra-batch duplicate err = %v, want ErrDuplicateTool", err)
	}
	if reg.Len() != 0 {
		t.Fatalf("Len() = %d after failed atomic batch, want 0", reg.Len())
	}

	maxLenName := "_" + strings.Repeat("a", 63)
	if err := reg.Register(newStubTool(maxLenName, tool.SideEffectReadOnly, "")); err != nil {
		t.Fatalf("Register(64-char name) error = %v", err)
	}
	if err := reg.Register(newStubTool("alpha", tool.SideEffectReadOnly, `{"description":"café"}`)); err != nil {
		t.Fatalf("Register(alpha) error = %v", err)
	}
	if err := reg.Register(newStubTool("beta", tool.SideEffectReadOnly, ""), newStubTool("alpha", tool.SideEffectMutating, "")); !errors.Is(err, tool.ErrDuplicateTool) {
		t.Fatalf("existing duplicate err = %v, want ErrDuplicateTool", err)
	}
	if !slices.Equal(reg.Names(), []string{maxLenName, "alpha"}) {
		t.Fatalf("Names() = %v after failed second batch, want [%s alpha]", reg.Names(), maxLenName)
	}
	if _, ok := reg.Get("beta"); ok {
		t.Fatal("Get(beta) = true after rejected batch, want false")
	}
	if alphaDef, ok := reg.Definition("alpha"); !ok || alphaDef.SideEffect != tool.SideEffectReadOnly {
		t.Fatalf("alpha Definition after rejected batch = (%+v, %v), want unchanged read_only", alphaDef, ok)
	}
}

func TestRegistryLexicographicOrderAndByteStability(t *testing.T) {
	t.Parallel()

	prettySchema := "{\n  \"type\": \"object\",\n  \"properties\": {\n    \"path\": { \"type\": \"string\" }\n  }\n}"
	compactSchema := `{"type":"object","properties":{"path":{"type":"string"}}}`

	buildTools := func(order []string, schema string) []tool.Tool {
		out := make([]tool.Tool, len(order))
		for i, name := range order {
			se := tool.SideEffectReadOnly
			if name == "write" || name == "bash" {
				se = tool.SideEffectMutating
			}
			out[i] = newStubTool(name, se, schema)
		}
		return out
	}

	orders := [][]string{
		{"write", "read", "bash", "grep", "alpha-tool"},
		{"alpha-tool", "bash", "grep", "read", "write"},
		{"grep", "alpha-tool", "write", "bash", "read"},
	}

	var baselineBytes []byte
	wantOrder := []string{"alpha-tool", "bash", "grep", "read", "write"}

	for i, ord := range orders {
		reg := tool.NewRegistry()
		schema := compactSchema
		if i%2 == 1 {
			schema = prettySchema
		}
		if err := reg.Register(buildTools(ord, schema)...); err != nil {
			t.Fatalf("order %d Register error = %v", i, err)
		}
		if got := reg.Names(); !slices.Equal(got, wantOrder) {
			t.Fatalf("order %d Names() = %v, want %v", i, got, wantOrder)
		}

		modelDefs := reg.ModelDefinitions()
		if got := modelDefNames(modelDefs); !slices.Equal(got, wantOrder) {
			t.Fatalf("order %d ModelDefinitions names = %v, want %v", i, got, wantOrder)
		}
		raw, err := json.Marshal(modelDefs)
		if err != nil {
			t.Fatalf("json.Marshal(ModelDefinitions) error = %v", err)
		}
		if i == 0 {
			baselineBytes = raw
		} else if !bytes.Equal(raw, baselineBytes) {
			t.Fatalf("order %d ModelDefinitions bytes differ:\n got: %s\nwant: %s", i, raw, baselineBytes)
		}
	}
}

func TestRegistryDeepCopyIsolationAndLookup(t *testing.T) {
	t.Parallel()

	// Zero-value Registry must work cleanly without NewRegistry().
	var reg tool.Registry
	if reg.Len() != 0 || len(reg.Definitions()) != 0 || len(reg.ModelDefinitions()) != 0 {
		t.Fatalf("unexpected non-empty zero Registry")
	}
	if _, ok := reg.Get("missing"); ok {
		t.Fatal("Get(missing) = true, want false")
	}
	if _, ok := reg.Definition("missing"); ok {
		t.Fatal("Definition(missing) = true, want false")
	}

	backingSchema := []byte(`{"type":"object","properties":{"k":{"type":"string"}}}`)
	st := &stubTool{
		name:       "read",
		desc:       "read file",
		schema:     backingSchema,
		sideEffect: tool.SideEffectReadOnly,
	}
	if err := reg.Register(st); err != nil {
		t.Fatalf("Register error = %v", err)
	}

	// Mutating source slice and returned Definition/ModelDefinition buffers must not affect registry.
	backingSchema[0] = 'X'
	gotDef, ok := reg.Definition("read")
	if !ok {
		t.Fatal("Definition(read) = false, want true")
	}
	gotDef.Parameters[0] = 'Y'

	defs := reg.Definitions()
	defs[0].Parameters[0] = 'Z'

	modelDefs := reg.ModelDefinitions()
	modelDefs[0].Parameters[0] = 'W'

	fresh := reg.ModelDefinitions()
	wantSchema := []byte(`{"type":"object","properties":{"k":{"type":"string"}}}`)
	if !bytes.Equal(fresh[0].Parameters, wantSchema) {
		t.Fatalf("registry schema corrupted: got %s, want %s", fresh[0].Parameters, wantSchema)
	}

	gotTool, ok := reg.Get("read")
	if !ok {
		t.Fatal("Get(read) = false, want true")
	}
	res, err := gotTool.Execute(context.Background(), tool.Call{ToolName: "read"})
	if err != nil || res.Output != "ok:read" {
		t.Fatalf("Execute = (%+v, %v), want (ok:read, nil)", res, err)
	}
}

func TestRegistryConcurrency(t *testing.T) {
	t.Parallel()

	reg := tool.NewRegistry()
	const writers = 8
	const readers = 8

	var wg sync.WaitGroup
	errs := make(chan error, writers*5+readers*5)

	for w := range writers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := range 5 {
				name := fmt.Sprintf("tool_%02d_%02d", id, j)
				if err := reg.Register(newStubTool(name, tool.SideEffectReadOnly, pathSchema)); err != nil {
					errs <- err
				}
			}
		}(w)
	}

	for range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				names := reg.Names()
				if !slices.IsSorted(names) {
					errs <- fmt.Errorf("Names() not sorted: %v", names)
					return
				}
				defs := reg.Definitions()
				if !slices.IsSorted(defNames(defs)) {
					errs <- fmt.Errorf("Definitions() not sorted: %v", defNames(defs))
					return
				}
				mdefs := reg.ModelDefinitions()
				if len(mdefs) < len(defs) {
					errs <- fmt.Errorf("monotonic growth violated: mdefs=%d < defs=%d", len(mdefs), len(defs))
					return
				}
				filtered, err := reg.Filter(tool.ToolProfileReadOnly)
				if err != nil {
					errs <- err
					return
				}
				if len(filtered) < len(mdefs) {
					errs <- fmt.Errorf("monotonic growth violated: filtered=%d < mdefs=%d", len(filtered), len(mdefs))
					return
				}
				if len(names) > 0 {
					if _, ok := reg.Definition(names[0]); !ok {
						errs <- fmt.Errorf("registered tool %q missing from Definition()", names[0])
						return
					}
					if tImpl, ok := reg.Get(names[0]); ok {
						if _, err := tImpl.Execute(context.Background(), tool.Call{ToolName: names[0]}); err != nil {
							errs <- err
							return
						}
					}
				}
			}
		}()
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent registry error: %v", err)
	}
	if reg.Len() != writers*5 {
		t.Fatalf("final Len() = %d, want %d", reg.Len(), writers*5)
	}
}
