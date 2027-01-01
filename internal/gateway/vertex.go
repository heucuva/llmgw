package gateway

import (
	"regexp"
	"slices"
	"strings"
)

const VertexGenerateContent = "vertex-generate-content"

var (
	vertexProject = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	vertexModel   = regexp.MustCompile(`^gemini-[a-z0-9]+([.-][a-z0-9]+)*$`)
)

func VertexLocations() []string {
	return []string{
		"asia-east1", "asia-east2", "asia-northeast1", "asia-northeast3", "asia-south1", "asia-southeast1",
		"australia-southeast1", "europe-central2", "europe-north1", "europe-southwest1", "europe-west1",
		"europe-west2", "europe-west3", "europe-west4", "europe-west6", "europe-west8", "europe-west9",
		"me-central1", "me-central2", "me-west1", "northamerica-northeast1", "southamerica-east1",
		"us-central1", "us-east1", "us-east4", "us-east5", "us-south1", "us-west1", "us-west4", "global",
	}
}

func VertexURL(project, location string) string {
	if !vertexProject.MatchString(project) || !slices.Contains(VertexLocations(), location) {
		return ""
	}

	host := "aiplatform.googleapis.com"
	if location != "global" {
		host = location + "-" + host
	}

	return "https://" + host + "/v1/projects/" + project + "/locations/" + location + "/publishers/google"
}

func (target Target) VertexLocation() string {
	_, resource, ok := strings.Cut(target.BaseURL, "/v1/projects/")
	if !ok {
		return ""
	}

	project, rest, _ := strings.Cut(resource, "/locations/")
	location, _, _ := strings.Cut(rest, "/")
	if VertexURL(project, location) != target.BaseURL {
		return ""
	}

	return location
}
