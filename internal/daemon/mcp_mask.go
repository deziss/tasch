package daemon

import "regexp"

// Job commands and output can carry credentials (a --token flag, a DSN). They are
// hidden before an MCP answer leaves, because it goes to a model and into its host's
// logs. A secret can have a form no rule knows (mysql -pSECRET), so this lowers the
// risk and does not end it: the README says so.
var (
	mcpSecretInText = regexp.MustCompile(`(?i)((?:^|\s)--?[\w.-]*(?:pass|secret|token|credential|private|api[_-]?key)[\w.-]*\s+)("[^"]*"|'[^']*'|[^\s"']+)`)
	mcpSecretAssign = regexp.MustCompile(`(?i)([\w.-]*(?:pass|secret|token|credential|private|api[_-]?key)[\w.-]*=)("[^"]*"|'[^']*'|[^\s"']+)`)
	mcpBearerInText = regexp.MustCompile(`(?i)(\bbearer\s+)[^\s"']+`)
	mcpURLPassword  = regexp.MustCompile(`(\w://[^\s/:@]*):[^\s/]+@`)
)

// maskCommand hides values given to secret-looking options and variables.
func maskCommand(s string) string {
	return maskCredentials(mcpSecretInText.ReplaceAllString(s, "${1}***"))
}

// maskCredentials is the milder rule for job output, where "token 5 of 10" is prose
// and must stay readable: only assignments, bearer headers and passwords in addresses.
func maskCredentials(s string) string {
	s = mcpSecretAssign.ReplaceAllString(s, "${1}***")
	s = mcpBearerInText.ReplaceAllString(s, "${1}***")
	return mcpURLPassword.ReplaceAllString(s, "${1}:***@")
}

// maskJob masks the free text of one job object in place.
func maskJob(job map[string]any) {
	if c, ok := job["command"].(string); ok {
		job["command"] = maskCommand(c)
	}
	if e, ok := job["error"].(string); ok {
		job["error"] = maskCredentials(e)
	}
}
