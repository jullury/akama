package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func UploadGitLabImage(token, repoURL string, imageData []byte) (string, error) {
	projectPath, err := gitLabProjectPath(repoURL)
	if err != nil {
		return "", err
	}

	encodedPath := strings.ReplaceAll(projectPath, "/", "%2F")
	url := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/uploads", encodedPath)

	mimeType := http.DetectContentType(imageData)
	ext := ".png"
	switch {
	case strings.HasPrefix(mimeType, "image/jpeg"):
		ext = ".jpg"
	case strings.HasPrefix(mimeType, "image/gif"):
		ext = ".gif"
	case strings.HasPrefix(mimeType, "image/webp"):
		ext = ".webp"
	}

	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)

	fw, err := w.CreateFormFile("file", fmt.Sprintf("image%d%s", time.Now().UnixNano(), ext))
	if err != nil {
		return "", fmt.Errorf("create form file: %w", err)
	}
	if _, err := fw.Write(imageData); err != nil {
		return "", fmt.Errorf("write image data: %w", err)
	}
	if err := w.Close(); err != nil {
		return "", fmt.Errorf("close multipart: %w", err)
	}

	req, err := http.NewRequest("POST", url, &buf)
	if err != nil {
		return "", fmt.Errorf("create upload request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", w.FormDataContentType())

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("upload image: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 201 {
		b, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("GitLab API error %d: %s", resp.StatusCode, b)
	}

	var result struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("decode response: %w", err)
	}

	return result.URL, nil
}

type GitLabDeviceCode struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

// StartGitLabDeviceFlow initiates GitLab device flow.
// Requires a GitLab Application with device flow / native app option enabled.
func StartGitLabDeviceFlow(clientID string) (*GitLabDeviceCode, error) {
	form := url.Values{"client_id": {clientID}, "scope": {"api"}}
	req, err := http.NewRequest("POST", "https://gitlab.com/oauth/authorize_device", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("device code request: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	var dc GitLabDeviceCode
	if err := json.Unmarshal(raw, &dc); err != nil {
		return nil, fmt.Errorf("decode device code: %w", err)
	}
	if dc.DeviceCode == "" {
		return nil, fmt.Errorf("empty device code from GitLab: %s", raw)
	}
	return &dc, nil
}

// PollGitLabToken polls for the access token after the user authorizes.
func PollGitLabToken(clientID, clientSecret, deviceCode string) (string, error, int) {
	form := url.Values{
		"client_id":   {clientID},
		"device_code": {deviceCode},
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
	}
	// Le client_secret est ajouté seulement s'il a été configuré (évite de le
	// faire fuiter dans les binaires de release).
	if clientSecret != "" {
		form.Set("client_secret", clientSecret)
	}
	req, err := http.NewRequest("POST", "https://gitlab.com/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err, 0
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("poll token: %w", err), 0
	}
	defer resp.Body.Close()

	var result struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("decode token response: %w", err), 0
	}
	switch result.Error {
	case "":
		if result.AccessToken == "" {
			return "", fmt.Errorf("empty access token in response"), 0
		}
		return result.AccessToken, nil, 0
	case "authorization_pending", "slow_down":
		return "", ErrAuthPending, 0
	case "expired_token":
		return "", ErrAuthExpired, 0
	default:
		return "", fmt.Errorf("GitLab OAuth error: %s", result.Error), 0
	}
}

type GitLabIssue struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	IID         int    `json:"iid"`
}

type GitLabMR struct {
	WebURL string `json:"web_url"`
}

type GitLabMRRequest struct {
	Title        string `json:"title"`
	SourceBranch string `json:"source_branch"`
	TargetBranch string `json:"target_branch"`
	Description  string `json:"description"`
}

type GitLabIssueRequest struct {
	Title       string `json:"title"`
	Description string `json:"description"`
}

type GitLabIssueResponse struct {
	WebURL string `json:"web_url"`
	IID    int    `json:"iid"`
}

func CreateGitLabIssue(repoURL, token, title, body string) (string, error) {
	projectPath, err := gitLabProjectPath(repoURL)
	if err != nil {
		return "", err
	}
	encodedPath := strings.ReplaceAll(projectPath, "/", "%2F")
	url := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/issues", encodedPath)
	data, _ := json.Marshal(GitLabIssueRequest{Title: title, Description: body})
	req, err := http.NewRequest("POST", url, strings.NewReader(string(data)))
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("create issue: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 201 {
		b, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("GitLab API error %d: %s", resp.StatusCode, b)
	}
	var issue GitLabIssueResponse
	if err := json.NewDecoder(resp.Body).Decode(&issue); err != nil {
		return "", fmt.Errorf("decode issue: %w", err)
	}
	return issue.WebURL, nil
}

// fetchGitLabIssueNotes fetches the notes (comments) for a GitLab issue.
func fetchGitLabIssueNotes(projectPath string, issueIID int, token string) []string {
	encodedPath := strings.ReplaceAll(projectPath, "/", "%2F")
	url := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/issues/%d/notes", encodedPath, issueIID)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()

	var notes []struct {
		Body string `json:"body"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&notes); err != nil {
		return nil
	}

	var bodies []string
	for _, n := range notes {
		if n.Body != "" {
			bodies = append(bodies, n.Body)
		}
	}
	return bodies
}

func FetchGitLabIssue(repoURL, token string) (*GitLabIssue, error) {
	projectPath, issueIID, err := parseGitLabIssueURL(repoURL)
	if err != nil {
		return nil, err
	}

	encodedPath := strings.ReplaceAll(projectPath, "/", "%2F")
	url := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/issues/%d", encodedPath, issueIID)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch issue: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("GitLab API error %d: %s", resp.StatusCode, body)
	}

	var issue GitLabIssue
	if err := json.NewDecoder(resp.Body).Decode(&issue); err != nil {
		return nil, fmt.Errorf("decode issue: %w", err)
	}
	return &issue, nil
}

func GetGitLabDefaultBranch(repoURL, token string) (string, error) {
	projectPath, err := gitLabProjectPath(repoURL)
	if err != nil {
		return "", err
	}
	encodedPath := strings.ReplaceAll(projectPath, "/", "%2F")
	url := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s", encodedPath)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch project: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("GitLab API error %d: %s", resp.StatusCode, b)
	}
	var result struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("decode project: %w", err)
	}
	if result.DefaultBranch == "" {
		return "main", nil
	}
	return result.DefaultBranch, nil
}

func CreateGitLabMR(repoURL, token, title, branch, baseBranch, body string) (string, error) {
	projectPath, err := gitLabProjectPath(repoURL)
	if err != nil {
		return "", err
	}

	encodedPath := strings.ReplaceAll(projectPath, "/", "%2F")
	url := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/merge_requests", encodedPath)
	mrReq := GitLabMRRequest{
		Title:        title,
		SourceBranch: branch,
		TargetBranch: baseBranch,
		Description:  body,
	}

	data, err := json.Marshal(mrReq)
	if err != nil {
		return "", fmt.Errorf("marshal MR request: %w", err)
	}

	req, err := http.NewRequest("POST", url, strings.NewReader(string(data)))
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("create MR: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 201 {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("GitLab API error %d: %s", resp.StatusCode, body)
	}

	var mr GitLabMR
	if err := json.NewDecoder(resp.Body).Decode(&mr); err != nil {
		return "", fmt.Errorf("decode MR: %w", err)
	}
	return mr.WebURL, nil
}

func findGitLabMR(repoURL, token, branch string) (string, error) {
	projectPath, err := gitLabProjectPath(repoURL)
	if err != nil {
		return "", err
	}
	encodedPath := strings.ReplaceAll(projectPath, "/", "%2F")
	url := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/merge_requests?source_branch=%s&state=opened", encodedPath, branch)
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("find MR: %w", err)
	}
	defer resp.Body.Close()
	var mrs []GitLabMR
	if err := json.NewDecoder(resp.Body).Decode(&mrs); err != nil || len(mrs) == 0 {
		return "", fmt.Errorf("no open MR found for branch %s", branch)
	}
	return mrs[0].WebURL, nil
}

// GetGitLabCIStatus polls the GitLab Pipelines API for CI results on a branch.
func GetGitLabCIStatus(repoURL, token, branch string) (CIStatus, error) {
	projectPath, err := gitLabProjectPath(repoURL)
	if err != nil {
		return CIStatus{}, err
	}
	encodedPath := strings.ReplaceAll(projectPath, "/", "%2F")
	url := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/pipelines?ref=%s&per_page=1", encodedPath, branch)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return CIStatus{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := httpClient.Do(req)
	if err != nil {
		return CIStatus{}, fmt.Errorf("pipelines: %w", err)
	}
	defer resp.Body.Close()

	var pipelines []struct {
		Status string `json:"status"`
		WebURL string `json:"web_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&pipelines); err != nil || len(pipelines) == 0 {
		return CIStatus{State: "none"}, nil
	}

	switch pipelines[0].Status {
	case "success":
		return CIStatus{State: "success", URL: pipelines[0].WebURL}, nil
	case "failed", "canceled":
		return CIStatus{State: "failure", URL: pipelines[0].WebURL}, nil
	default:
		return CIStatus{State: "pending", URL: pipelines[0].WebURL}, nil
	}
}

// gitLabProjectPath extracts the owner/repo path from a plain repo URL or issue URL.
func gitLabProjectPath(rawURL string) (string, error) {
	rawURL = strings.TrimSuffix(rawURL, ".git")
	for _, sep := range []string{"/-/issues/", "/-/work_items/", "/issues/"} {
		if idx := strings.Index(rawURL, sep); idx != -1 {
			rawURL = rawURL[:idx]
			break
		}
	}
	path := strings.TrimPrefix(rawURL, "https://gitlab.com/")
	if path == rawURL {
		return "", fmt.Errorf("invalid GitLab URL: %s", rawURL)
	}
	return path, nil
}

func PostGitLabComment(issueURL, token, comment string) error {
	projectPath, issueIID, err := parseGitLabIssueURL(issueURL)
	if err != nil {
		return fmt.Errorf("parse issue URL: %w", err)
	}
	encodedPath := strings.ReplaceAll(projectPath, "/", "%2F")
	url := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/issues/%d/notes", encodedPath, issueIID)
	data, _ := json.Marshal(map[string]string{"body": comment})
	req, err := http.NewRequest("POST", url, strings.NewReader(string(data)))
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("post comment: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 201 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("GitLab API error %d: %s", resp.StatusCode, b)
	}
	return nil
}

// ListGitLabBranches fetches all branch names for a GitLab repository.
func ListGitLabBranches(repoURL, token string) ([]string, error) {
	projectPath, err := gitLabProjectPath(repoURL)
	if err != nil {
		return nil, err
	}
	encodedPath := strings.ReplaceAll(projectPath, "/", "%2F")
	url := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/repository/branches?per_page=100", encodedPath)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("PRIVATE-TOKEN", token)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list branches: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("GitLab API error %d: %s", resp.StatusCode, b)
	}
	var branches []struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&branches); err != nil {
		return nil, fmt.Errorf("decode branches: %w", err)
	}
	names := make([]string, 0, len(branches))
	for _, b := range branches {
		names = append(names, b.Name)
	}
	return names, nil
}

// ListGitLabIssuesByLabel returns open issues with the given label that were
// updated at or after since.
func ListGitLabIssuesByLabel(repoURL, token, label string, since time.Time) ([]IssueRef, error) {
	projectPath, err := gitLabProjectPath(repoURL)
	if err != nil {
		return nil, err
	}
	encodedPath := strings.ReplaceAll(projectPath, "/", "%2F")
	sinceStr := since.UTC().Format(time.RFC3339)
	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/issues?labels=%s&state=opened&updated_after=%s",
		encodedPath, url.QueryEscape(label), sinceStr)
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("PRIVATE-TOKEN", token)
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("gitlab list issues: status %d", resp.StatusCode)
	}
	var issues []struct {
		IID    int    `json:"iid"`
		Title  string `json:"title"`
		WebURL string `json:"web_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&issues); err != nil {
		return nil, err
	}
	var refs []IssueRef
	for _, iss := range issues {
		refs = append(refs, IssueRef{
			URL:   iss.WebURL,
			Title: iss.Title,
			ID:    fmt.Sprintf("%d", iss.IID),
		})
	}
	return refs, nil
}

func GetGitLabMRNotesSince(mrURL, token string, since time.Time) (string, error) {
	u := strings.TrimPrefix(mrURL, "https://gitlab.com/")
	idx := strings.Index(u, "/-/merge_requests/")
	if idx < 0 {
		return "", fmt.Errorf("invalid MR URL: %s", mrURL)
	}
	projectPath := url.PathEscape(u[:idx])
	mrIID := u[idx+len("/-/merge_requests/"):]

	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/merge_requests/%s/notes", projectPath, mrIID)
	req, _ := http.NewRequest("GET", apiURL, nil)
	req.Header.Set("PRIVATE-TOKEN", token)
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var notes []struct {
		Body      string    `json:"body"`
		CreatedAt time.Time `json:"created_at"`
		System    bool      `json:"system"`
	}
	json.NewDecoder(resp.Body).Decode(&notes)
	var parts []string
	for _, n := range notes {
		if !n.System && n.CreatedAt.After(since) && n.Body != "" {
			parts = append(parts, n.Body)
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

func parseGitLabIssueURL(repoURL string) (projectPath string, issueIID int, err error) {
	repoURL = strings.TrimSuffix(repoURL, ".git")
	for _, sep := range []string{"/-/issues/", "/-/work_items/", "/issues/"} {
		idx := strings.Index(repoURL, sep)
		if idx == -1 {
			continue
		}
		base := repoURL[:idx]
		rest := repoURL[idx+len(sep):]
		projectPath = strings.TrimPrefix(base, "https://gitlab.com/")
		fmt.Sscanf(rest, "%d", &issueIID)
		return
	}
	err = fmt.Errorf("invalid issue URL: %s", repoURL)
	return
}
