terraform {
  required_providers {
    pineconebyoc = {
      source  = "pinecone-io/pineconebyoc"
      version = "~> 0.2.0"
    }
  }
}

# Reads the user's access token from PINECONE_ACCESS_TOKEN_FILE, which `pc byoc` sets.
provider "pineconebyoc" {
  organization_id = "your-organization-id"
}
