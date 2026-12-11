# The validate stage's scenario for azurerm: three provider blocks, each with a few common resources, typed and
# untyped mixed. Everything here has to validate offline on every release tfpp profiles (v3.111.0 onwards), so it
# keeps to arguments that have not changed across v3, v4 and v5. Changing this file changes the scenario hash, and
# with it which releases' numbers can be compared.

terraform {
  required_providers {
    azurerm = { source = "hashicorp/azurerm" }
  }
}

provider "azurerm" {
  features {}
  subscription_id = "00000000-0000-0000-0000-000000000001"
}

provider "azurerm" {
  alias = "second"
  features {}
  subscription_id = "00000000-0000-0000-0000-000000000002"
}

provider "azurerm" {
  alias = "third"
  features {}
  subscription_id = "00000000-0000-0000-0000-000000000003"
}

resource "azurerm_resource_group" "a" {
  name     = "tfpp-a"
  location = "westeurope"
}

resource "azurerm_virtual_network" "a" {
  name                = "tfpp"
  resource_group_name = azurerm_resource_group.a.name
  location            = azurerm_resource_group.a.location
  address_space       = ["10.0.0.0/16"]
}

resource "azurerm_storage_account" "a" {
  name                     = "tfppa"
  resource_group_name      = azurerm_resource_group.a.name
  location                 = azurerm_resource_group.a.location
  account_tier             = "Standard"
  account_replication_type = "LRS"
}

resource "azurerm_service_plan" "a" {
  name                = "tfpp"
  resource_group_name = azurerm_resource_group.a.name
  location            = azurerm_resource_group.a.location
  os_type             = "Linux"
  sku_name            = "B1"
}

resource "azurerm_resource_group" "b" {
  provider = azurerm.second
  name     = "tfpp-b"
  location = "westeurope"
}

resource "azurerm_user_assigned_identity" "b" {
  provider            = azurerm.second
  name                = "tfpp"
  resource_group_name = azurerm_resource_group.b.name
  location            = azurerm_resource_group.b.location
}

resource "azurerm_log_analytics_workspace" "b" {
  provider            = azurerm.second
  name                = "tfpp-b"
  resource_group_name = azurerm_resource_group.b.name
  location            = azurerm_resource_group.b.location
}

resource "azurerm_public_ip" "b" {
  provider            = azurerm.second
  name                = "tfpp-b"
  resource_group_name = azurerm_resource_group.b.name
  location            = azurerm_resource_group.b.location
  allocation_method   = "Static"
}

resource "azurerm_resource_group" "c" {
  provider = azurerm.third
  name     = "tfpp-c"
  location = "westeurope"
}

resource "azurerm_container_app_environment" "c" {
  provider            = azurerm.third
  name                = "tfpp"
  resource_group_name = azurerm_resource_group.c.name
  location            = azurerm_resource_group.c.location
}

data "azurerm_client_config" "c" {
  provider = azurerm.third
}
