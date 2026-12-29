package vpcimage

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/IBM/vpc-go-sdk/vpcv1"
	"github.com/go-openapi/strfmt"
)

func sp(s string) *string { return &s }

func img(id, name, osName string, created time.Time) vpcv1.Image {
	dt := strfmt.DateTime(created)
	return vpcv1.Image{
		ID:              sp(id),
		Name:            sp(name),
		CRN:             sp("crn:" + id),
		Status:          sp("available"),
		Visibility:      sp("private"),
		CreatedAt:       &dt,
		OperatingSystem: &vpcv1.OperatingSystem{Name: sp(osName)},
		ResourceGroup:   &vpcv1.ResourceGroupReference{ID: sp("rg1")},
	}
}

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func TestConfigure(t *testing.T) {
	good := map[string]interface{}{"api_key": "k", "region": "us-south"}
	var d Datasource
	if err := d.Configure(good); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d.config.Status != "available" {
		t.Errorf("status default = %q", d.config.Status)
	}
	if d.config.Endpoint != "https://us-south.iaas.cloud.ibm.com/v1/" {
		t.Errorf("endpoint default = %q", d.config.Endpoint)
	}

	bad := []map[string]interface{}{
		{"region": "us-south"},
		{"api_key": "k"},
		{"api_key": "k", "iam_service_api_key": "s", "desired_iam_id": "x", "region": "r"},
		{"api_key": "k", "region": "r", "status": "bogus"},
		{"api_key": "k", "region": "r", "visibility": "shared"},
		{"api_key": "k", "region": "r", "name_regex": "("},
		{"api_key": "k", "region": "r", "tags": []string{""}},
	}
	for i, raw := range bad {
		var d Datasource
		if err := d.Configure(raw); err == nil {
			t.Errorf("case %d: expected an error", i)
		}
	}
}

func TestFilterImages(t *testing.T) {
	images := []vpcv1.Image{
		img("1", "web-v1", "ubuntu-24", t0),
		img("2", "web-v2", "rhel-9", t0),
		img("3", "db-v1", "ubuntu-24", t0),
	}
	c := Config{nameRegex: regexp.MustCompile(`^web-`), OperatingSystem: "ubuntu-24"}
	got := filterImages(images, c)
	if len(got) != 1 || *got[0].ID != "1" {
		t.Fatalf("got %v", got)
	}
}

func TestSelectImage(t *testing.T) {
	images := func() []vpcv1.Image {
		return []vpcv1.Image{
			img("old", "a", "os", t0),
			img("new", "a", "os", t0.Add(48*time.Hour)),
			img("mid", "a", "os", t0.Add(24*time.Hour)),
		}
	}

	if _, err := selectImage(nil, Config{}, nil); err == nil {
		t.Error("expected error for no candidates")
	}
	if _, err := selectImage(images(), Config{}, nil); err == nil || !strings.Contains(err.Error(), "more than one") {
		t.Errorf("expected ambiguity error, got %v", err)
	}
	got, err := selectImage(images(), Config{MostRecent: true}, nil)
	if err != nil || *got.ID != "new" {
		t.Fatalf("most_recent: got %v, %v", got, err)
	}

	tags := map[string][]string{"crn:old": {"Approved"}, "crn:mid": {"approved", "x"}}
	lister := func(crn string) ([]string, error) { return tags[crn], nil }
	got, err = selectImage(images(), Config{MostRecent: true, Tags: []string{"approved"}}, lister)
	if err != nil || *got.ID != "mid" {
		t.Fatalf("tags: got %v, %v", got, err)
	}
	if _, err := selectImage(images(), Config{Tags: []string{"approved"}}, lister); err == nil {
		t.Error("expected ambiguity error with two tagged images and no most_recent")
	}
	if _, err := selectImage(images(), Config{Tags: []string{"missing"}}, lister); err == nil {
		t.Error("expected no-match error")
	}

	failing := func(string) ([]string, error) { return nil, fmt.Errorf("boom") }
	if _, err := selectImage(images(), Config{Tags: []string{"a"}}, failing); err == nil {
		t.Error("expected tag lookup error")
	}
}

// TestExecute runs the data source against fake IAM and VPC servers, covering
// authentication, the filters sent to the API and pagination.
func TestExecute(t *testing.T) {
	var queries []string
	mux := http.NewServeMux()
	mux.HandleFunc("/identity/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"access_token":"tok","refresh_token":"r","token_type":"Bearer","expires_in":3600,"expiration":%d}`, time.Now().Add(time.Hour).Unix())
	})
	var srv *httptest.Server
	mux.HandleFunc("/v1/images", func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		page := map[string]interface{}{"first": map[string]string{"href": "x"}, "limit": 100, "total_count": 2}
		if r.URL.Query().Get("start") == "" {
			page["images"] = []vpcv1.Image{img("i1", "web-1", "ubuntu-24", t0)}
			page["next"] = map[string]string{"href": srv.URL + "/v1/images?start=p2"}
		} else {
			page["images"] = []vpcv1.Image{img("i2", "web-2", "ubuntu-24", t0.Add(time.Hour))}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(page)
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()

	var d Datasource
	err := d.Configure(map[string]interface{}{
		"api_key":           "k",
		"region":            "us-south",
		"iam_url":           srv.URL,
		"vpc_endpoint_url":  srv.URL + "/v1/",
		"name_regex":        "^web-",
		"operating_system":  "ubuntu-24",
		"visibility":        "private",
		"most_recent":       true,
		"resource_group_id": "rg1",
	})
	if err != nil {
		t.Fatal(err)
	}
	val, err := d.Execute()
	if err != nil {
		t.Fatal(err)
	}
	if got := val.GetAttr("id").AsString(); got != "i2" {
		t.Errorf("id = %q, want i2", got)
	}
	if got := val.GetAttr("operating_system").AsString(); got != "ubuntu-24" {
		t.Errorf("operating_system = %q", got)
	}
	if len(queries) != 2 {
		t.Fatalf("expected 2 page requests, got %v", queries)
	}
	for _, want := range []string{"status=available", "visibility=private", "resource_group.id=rg1"} {
		if !strings.Contains(queries[0], want) {
			t.Errorf("first query %q lacks %q", queries[0], want)
		}
	}
	if !strings.Contains(queries[1], "start=p2") {
		t.Errorf("second query %q lacks start=p2", queries[1])
	}
}
