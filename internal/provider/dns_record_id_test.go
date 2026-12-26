package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/bearcode33/terraform-provider-godaddy/internal/godaddy"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	resourceschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func dnsRecordSchema(t *testing.T) resourceschema.Schema {
	t.Helper()
	var resp resource.SchemaResponse
	(&DNSRecordResource{}).Schema(context.Background(), resource.SchemaRequest{}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Schema() diagnostics: %v", resp.Diagnostics)
	}
	return resp.Schema
}

// dnsRecordObject builds a godaddy_dns_record object with the given values
// and every other attribute null.
func dnsRecordObject(t *testing.T, s resourceschema.Schema, values map[string]tftypes.Value) tftypes.Value {
	t.Helper()
	objectType := s.Type().TerraformType(context.Background()).(tftypes.Object)
	attrs := map[string]tftypes.Value{}
	for name, attrType := range objectType.AttributeTypes {
		attrs[name] = tftypes.NewValue(attrType, nil)
	}
	for name, value := range values {
		if _, ok := attrs[name]; !ok {
			t.Fatalf("no attribute %q in the schema", name)
		}
		attrs[name] = value
	}
	return tftypes.NewValue(objectType, attrs)
}

func str(v string) tftypes.Value {
	return tftypes.NewValue(tftypes.String, v)
}

func TestRecordIDModifier(t *testing.T) {
	ctx := context.Background()
	s := dnsRecordSchema(t)
	record := map[string]tftypes.Value{
		"domain": str("example.com"),
		"type":   str("TXT"),
		"name":   str("_dmarc"),
		"data":   str("v=DMARC1; p=reject; rua=mailto:new@example.com"),
	}

	tests := []struct {
		name string
		plan tftypes.Value
		want types.String
	}{
		{
			name: "planned from the record, not kept from state",
			plan: dnsRecordObject(t, s, record),
			want: types.StringValue("example.com/TXT/_dmarc/v=DMARC1; p=reject; rua=mailto:new@example.com"),
		},
		{
			name: "unknown while data is unknown",
			plan: dnsRecordObject(t, s, map[string]tftypes.Value{
				"domain": record["domain"], "type": record["type"], "name": record["name"],
				"data": tftypes.NewValue(tftypes.String, tftypes.UnknownValue),
			}),
			want: types.StringUnknown(),
		},
		{
			name: "left alone on destroy",
			plan: tftypes.NewValue(s.Type().TerraformType(ctx), nil),
			want: types.StringUnknown(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := planmodifier.StringRequest{
				Plan:       tfsdk.Plan{Schema: s, Raw: tt.plan},
				PlanValue:  types.StringUnknown(),
				StateValue: types.StringValue("example.com/TXT/_dmarc/v=DMARC1; p=reject; rua=mailto:old@example.com"),
			}
			resp := &planmodifier.StringResponse{PlanValue: req.PlanValue}
			recordIDModifier{}.PlanModifyString(ctx, req, resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("diagnostics: %v", resp.Diagnostics)
			}
			if !resp.PlanValue.Equal(tt.want) {
				t.Errorf("planned id = %v, want %v", resp.PlanValue, tt.want)
			}
		})
	}
}

func TestImportStateSetsIDAndAllowOverwrite(t *testing.T) {
	ctx := context.Background()
	s := dnsRecordSchema(t)
	resp := &resource.ImportStateResponse{State: tfsdk.State{Schema: s, Raw: tftypes.NewValue(s.Type().TerraformType(ctx), nil)}}

	// DKIM keys are base64 and often contain "/".
	importID := "example.com/TXT/google._domainkey/v=DKIM1; k=rsa; p=MIIB/abc+def=="
	(&DNSRecordResource{}).ImportState(ctx, resource.ImportStateRequest{ID: importID}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("ImportState() diagnostics: %v", resp.Diagnostics)
	}

	var got DNSRecordResourceModel
	resp.Diagnostics.Append(resp.State.Get(ctx, &got)...)
	if resp.Diagnostics.HasError() {
		t.Fatalf("State.Get() diagnostics: %v", resp.Diagnostics)
	}
	if got.Data.ValueString() != "v=DKIM1; k=rsa; p=MIIB/abc+def==" {
		t.Errorf("data = %q, want the part after the third /", got.Data.ValueString())
	}
	if got.ID.ValueString() != importID {
		t.Errorf("id = %q, want %q", got.ID.ValueString(), importID)
	}
	if !got.AllowOverwrite.Equal(types.BoolValue(false)) {
		t.Errorf("allow_overwrite = %v, want false (null plans a no-op update against the schema default)", got.AllowOverwrite)
	}
}

// toServer sends every request to a test server, whatever its host.
type toServer struct{ url *url.URL }

func (s toServer) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme = s.url.Scheme
	req.URL.Host = s.url.Host
	return http.DefaultTransport.RoundTrip(req)
}

func TestReadSetsCurrentID(t *testing.T) {
	ctx := context.Background()
	live := []godaddy.DNSRecord{{Type: "TXT", Name: "_dmarc", Data: "v=DMARC1; p=reject; rua=mailto:new@example.com", TTL: 600}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/domains/example.com/records/TXT/_dmarc" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(live)
	}))
	defer server.Close()
	serverURL, _ := url.Parse(server.URL)
	r := &DNSRecordResource{client: godaddy.NewClient("key", "secret", godaddy.WithHTTPClient(&http.Client{Transport: toServer{serverURL}}))}
	s := dnsRecordSchema(t)

	for name, storedID := range map[string]string{
		"id from create without the data": "example.com/TXT/_dmarc",
		"id kept from before an update":   "example.com/TXT/_dmarc/v=DMARC1; p=reject; rua=mailto:old@example.com",
	} {
		t.Run(name, func(t *testing.T) {
			state := tfsdk.State{Schema: s, Raw: dnsRecordObject(t, s, map[string]tftypes.Value{
				"id":              str(storedID),
				"domain":          str("example.com"),
				"type":            str("TXT"),
				"name":            str("_dmarc"),
				"data":            str(live[0].Data),
				"ttl":             tftypes.NewValue(tftypes.Number, 600),
				"allow_overwrite": tftypes.NewValue(tftypes.Bool, false),
			})}
			resp := &resource.ReadResponse{State: state}
			r.Read(ctx, resource.ReadRequest{State: state}, resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("Read() diagnostics: %v", resp.Diagnostics)
			}

			var got DNSRecordResourceModel
			resp.Diagnostics.Append(resp.State.Get(ctx, &got)...)
			want := recordID("example.com", "TXT", "_dmarc", live[0].Data)
			if got.ID.ValueString() != want {
				t.Errorf("id = %q, want %q", got.ID.ValueString(), want)
			}
		})
	}
}
