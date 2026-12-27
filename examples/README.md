# Examples

These examples feed the generated docs. Each is a snippet, not a configuration to apply on its own.

The docs tool reads only these paths:

* `provider/provider.tf` for the provider page
* `resources/<resource name>/resource.tf` for that resource's page

`templates/` can include other files by name with `tffile`.
