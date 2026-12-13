# Terraform provider for the Hugging Face Hub

Manages repositories on the [Hugging Face Hub](https://huggingface.co) with
Terraform: `toushun/huggingface` on the Terraform Registry.

- **`huggingface_repo`**: a model, dataset or space repository. Creates and
  deletes it, and keeps its settings in line with the configuration:
  visibility (`public`, `private`, or `protected` for spaces), gating
  (`off`, `auto`, `manual`), and whether discussions are disabled. A new
  name or organization moves the repo in place (the Hub redirects the old
  name); a new type or space SDK replaces it. `deletion_protection`
  (default `true`, held in the Terraform state only) makes destroy and
  replacement fail until it is set to `false`.
- **`huggingface_whoami`** (data source): the account behind the token, its
  organizations and roles, and the token's name and role.
- **`huggingface_organization`** (data source): an existing organization's
  public overview; it fails if no organization has the name. Organizations
  themselves are made on the website: the Hub API cannot create, rename or
  delete one.

Repository contents (files, commits, model cards) and Space runtime settings
(hardware, secrets, variables, volumes) are not managed.

```terraform
terraform {
  required_providers {
    huggingface = { source = "toushun/huggingface" }
  }
}

provider "huggingface" {} # token from HF_TOKEN

resource "huggingface_repo" "weights" {
  type                 = "model"
  organization         = "example-org"
  name                 = "tiny-model"
  visibility           = "public"
  gated                = "manual"
  discussions_disabled = false
}
```

Existing repos are imported by `type/organization/name`:

```shell
terraform import huggingface_repo.weights model/example-org/tiny-model
```

Full documentation is in [docs/](docs/).

## Behaviour and limitations

- **`discussions_disabled` cannot be read back.** The Hub accepts the
  setting but returns it in no API response, so a change made outside
  Terraform is not detected, and an imported repo has no value for it: the
  first apply after an import writes the configured value.
- **Missing and invisible repos look the same.** The Hub answers "not
  found" for a repo that does not exist and for one the token cannot see.
  Either way, a refresh drops the repo from the state and the next apply
  tries to create it. Any other error (a rejected token, a gated or
  disabled repo, a rate limit) fails the plan and leaves the state alone.
- **Moves outside Terraform are followed.** A refresh follows the Hub's
  redirect from the old name, records where the repo is now (with a
  warning), and the next apply moves it back to the configured name.
- **Spaces cannot be gated** (`gated` must be `"off"`), and only spaces can
  be `protected`.
- Requests are retried on 408, 429, 5xx and network errors, waiting what
  the Hub's `RateLimit` or `Retry-After` headers ask for, else backing off
  from 1 s to 8 s, at most 5 times. Creates and moves are not re-sent after
  a 5xx or a network error, since the Hub may have acted on them.
- Names are checked at plan time by the rules of huggingface_hub's
  `validate_repo_id`.

## Development

```shell
go test ./...      # offline: an in-memory fake Hub, driven by the real terraform CLI
go generate ./...  # regenerate docs/ with tfplugindocs
```

The tests need `terraform` on `PATH` and never contact huggingface.co.

`internal/hub/testdata/huggingface_hub` holds the huggingface_hub source
files this provider's behaviour was ported from, unmodified.
`internal/hub/ported_test.go` reads them and fails when the library's
request fields, retry defaults, error rules or name rules no longer match
the port (`internal/hub/testdata/ported.json` records which request fields
are ported, and why the others are not). To check a newer release:

```shell
scripts/update-huggingface-hub-source.sh 2.8.0 && go test ./internal/hub/
```

## Attribution

Endpoints and behaviour follow huggingface_hub's `hf_api.py` (Apache-2.0),
<https://github.com/huggingface/huggingface_hub>: the request shapes of
`create_repo`, `delete_repo`, `update_repo_settings` and `move_repo`, the
error handling of `hf_raise_for_status`, the retries of `http_backoff`, and
`validate_repo_id`. The files under `internal/hub/testdata/huggingface_hub`
are copies of that project's source, under its licence (included there).

## Licence

[MPL-2.0](LICENSE).
