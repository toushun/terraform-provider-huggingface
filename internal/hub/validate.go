package hub

// Repo ID validation ported from huggingface_hub's validate_repo_id
// (utils/_validators.py, 2.7.0, Apache-2.0). Like the library, this is not
// the Hub's full validation, only what can be caught before a request:
//
//   - "repo_name" or "namespace/repo_name", each part 1 to 96 characters;
//   - ASCII letters, digits, '-', '_' and '.'; no part starts or ends with
//     '-' or '.';
//   - no "--" or "..";
//   - no ".git" at the end.

import (
	"fmt"
	"regexp"
	"strings"
)

// repoIDRe is REPO_ID_REGEX. Go's \w and \b are ASCII-only, as re.ASCII
// makes them in the library.
var repoIDRe = regexp.MustCompile(`^(\b[\w\-.]{1,96}\b/)?\b[\w\-.]{1,96}\b$`)

// ValidateRepoID is validate_repo_id, with its messages.
func ValidateRepoID(repoID string) error {
	if strings.Count(repoID, "/") > 1 {
		return fmt.Errorf("Repo id must be in the form 'repo_name' or 'namespace/repo_name': '%s'.", repoID)
	}
	if !repoIDRe.MatchString(repoID) {
		return fmt.Errorf("Repo id must use alphanumeric chars, '-', '_' or '.'."+
			" The name cannot start or end with '-' or '.' and the maximum length is 96: '%s'.", repoID)
	}
	if strings.Contains(repoID, "--") || strings.Contains(repoID, "..") {
		return fmt.Errorf("Cannot have -- or .. in repo_id: '%s'.", repoID)
	}
	if strings.HasSuffix(repoID, ".git") {
		return fmt.Errorf("Repo_id cannot end by '.git': '%s'.", repoID)
	}
	return nil
}

// ValidateName checks a repo name (the part after the namespace).
func ValidateName(name string) error {
	if strings.Contains(name, "/") {
		return fmt.Errorf("A repo name cannot contain '/': '%s'. Put the namespace in organization.", name)
	}
	return ValidateRepoID(name)
}

// ValidateNamespace checks a namespace (user or organization) by the same
// rules; ".git" is only forbidden at the end of the whole repo ID.
func ValidateNamespace(ns string) error {
	if strings.Contains(ns, "/") {
		return fmt.Errorf("A namespace cannot contain '/': '%s'.", ns)
	}
	if err := ValidateRepoID(ns + "/x"); err != nil {
		return fmt.Errorf("Namespace must use alphanumeric chars, '-', '_' or '.', cannot start or end with '-' or '.',"+
			" cannot have -- or .., and the maximum length is 96: '%s'.", ns)
	}
	return nil
}

// checkRepo validates what a request puts into a URL path or body, so a
// bad name fails here rather than reaching some other Hub endpoint.
func checkRepo(typ, org, name string) error {
	if err := checkType(typ); err != nil {
		return err
	}
	if err := ValidateNamespace(org); err != nil {
		return err
	}
	return ValidateName(name)
}
