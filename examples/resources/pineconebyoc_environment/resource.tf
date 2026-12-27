resource "pineconebyoc_environment_name" "this" {
  cloud  = "aws"
  region = "us-east-1"
}

ephemeral "aws_eks_cluster_auth" "this" {
  name = aws_eks_cluster.this.name
}

resource "pineconebyoc_environment" "this" {
  cloud            = pineconebyoc_environment_name.this.cloud
  region           = pineconebyoc_environment_name.this.region
  environment_name = pineconebyoc_environment_name.this.name
  org_id           = pineconebyoc_environment_name.this.org_id
  issuer_url       = aws_eks_cluster.this.identity[0].oidc[0].issuer

  cluster_host_wo           = aws_eks_cluster.this.endpoint
  cluster_ca_certificate_wo = base64decode(aws_eks_cluster.this.certificate_authority[0].data)
  cluster_token_wo          = ephemeral.aws_eks_cluster_auth.this.token

  # Defaults, shown for reference.
  is_public_endpoint_enabled = true

  # Set only to serve the environment under your own domain.
  # domain = "example.com"
}
