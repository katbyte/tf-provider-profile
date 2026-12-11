# The validate stage's scenario for azuread: three provider blocks, each with a few common resources. Everything here
# has to validate offline on every release tfpp profiles (v3.0.0 onwards). Changing this file changes the scenario
# hash, and with it which releases' numbers can be compared.

terraform {
  required_providers {
    azuread = { source = "hashicorp/azuread" }
  }
}

provider "azuread" {
  tenant_id = "00000000-0000-0000-0000-000000000001"
}

provider "azuread" {
  alias     = "second"
  tenant_id = "00000000-0000-0000-0000-000000000002"
}

provider "azuread" {
  alias     = "third"
  tenant_id = "00000000-0000-0000-0000-000000000003"
}

resource "azuread_application" "a" {
  display_name = "tfpp-a"
}

resource "azuread_service_principal" "a" {
  client_id = azuread_application.a.client_id
}

resource "azuread_group" "a" {
  display_name     = "tfpp-a"
  security_enabled = true
}

resource "azuread_group_member" "a" {
  group_object_id  = azuread_group.a.object_id
  member_object_id = azuread_service_principal.a.object_id
}

resource "azuread_application_registration" "b" {
  provider     = azuread.second
  display_name = "tfpp-b"
}

resource "azuread_application_password" "b" {
  provider       = azuread.second
  application_id = azuread_application_registration.b.id
}

resource "azuread_group" "b" {
  provider         = azuread.second
  display_name     = "tfpp-b"
  security_enabled = true
}

resource "azuread_user" "c" {
  provider            = azuread.third
  user_principal_name = "tfpp@example.com"
  display_name        = "tfpp"
  password            = "not-a-real-password-1!"
}

resource "azuread_group" "c" {
  provider         = azuread.third
  display_name     = "tfpp-c"
  security_enabled = true
}

data "azuread_client_config" "c" {
  provider = azuread.third
}
