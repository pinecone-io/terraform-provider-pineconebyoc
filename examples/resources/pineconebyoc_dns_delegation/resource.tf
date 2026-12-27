resource "aws_route53_zone" "environment" {
  name = pineconebyoc_environment.this.environment_fqdn
}

resource "pineconebyoc_dns_delegation" "this" {
  org_id         = pineconebyoc_environment.this.org_id
  environment_id = pineconebyoc_environment.this.id
  subdomain      = pineconebyoc_environment.this.subdomain
  name_servers   = aws_route53_zone.environment.name_servers
}
