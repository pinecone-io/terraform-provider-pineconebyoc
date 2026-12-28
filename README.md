# Terraform Provider for Pinecone BYOC

The Terraform Provider for Pinecone BYOC registers a Pinecone BYOC environment with Pinecone. The
[BYOC module](https://github.com/pinecone-io/terraform-pinecone-byoc) calls it, and the cloud's
own provider builds the rest of the environment. To install an environment, see
[Deploy BYOC](https://docs.pinecone.io/guides/production/bring-your-own-cloud/deploy).

If you find a security issue in this provider, please
[report it privately](https://github.com/pinecone-io/terraform-provider-pineconebyoc/security/advisories/new)
rather than in a public issue.

## Requirements

- [Terraform](https://developer.hashicorp.com/terraform/install) or [OpenTofu](https://opentofu.org/docs/intro/install/)
  1.11 or later, for write-only attributes. The BYOC module needs the same.

## Installing the provider

`terraform init` installs the provider from its `source` address, `pinecone-io/pineconebyoc`. You can
also download a release for your platform from the
[releases](https://github.com/pinecone-io/terraform-provider-pineconebyoc/releases) page.

## Usage

```terraform
terraform {
  required_providers {
    pineconebyoc = {
      source  = "pinecone-io/pineconebyoc"
      version = "~> 0.3.0"
    }
  }
}

provider "pineconebyoc" {}

resource "pineconebyoc_environment_name" "this" {
  cloud  = "aws"
  region = "us-east-1"
}
```

### Authentication

The provider authenticates as the organization owner or manager logged in to the Pinecone CLI (`pc`). See
[Bring your own cloud](https://docs.pinecone.io/guides/production/bring-your-own-cloud).

### Resources

| Resource | Purpose |
| --- | --- |
| [`pineconebyoc_environment_name`](docs/resources/environment_name.md) | Draws the environment's name, which the cloud resources take |
| [`pineconebyoc_environment`](docs/resources/environment.md) | Registers the environment once its cluster exists |
| [`pineconebyoc_dns_delegation`](docs/resources/dns_delegation.md) | Delegates the environment's subdomain of `pinecone.io` |
| [`pineconebyoc_dns_delegation_validation`](docs/resources/dns_delegation_validation.md) | Waits until the parent zone serves the delegation |
| [`pineconebyoc_amp_access`](docs/resources/amp_access.md) | Lets the environment's Prometheus write to Pinecone's AMP |

## Documentation

The [provider docs](docs/index.md) cover every argument. For BYOC itself, see
[Bring your own cloud](https://docs.pinecone.io/guides/production/bring-your-own-cloud) in the Pinecone docs.

## Examples

See the [examples](examples/) for each resource, and the
[BYOC module](https://github.com/pinecone-io/terraform-pinecone-byoc) for a complete environment.

## Support

Please create an [issue](https://github.com/pinecone-io/terraform-provider-pineconebyoc/issues) for any
support requests.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) for building the provider, testing local changes, and running the
test suite.

## License

[MPL-2.0](LICENSE).
