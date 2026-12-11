# The validate stage's scenario for aws: three provider blocks (two aliased), each with a few common resources, plugin
# sdk and plugin framework mixed. Everything here has to validate offline on every release tfpp profiles (v5.57.0
# onwards), so it keeps to arguments that have not changed across v5 and v6. Changing this file changes the scenario
# hash, and with it which releases' numbers can be compared.

terraform {
  required_providers {
    aws = { source = "hashicorp/aws" }
  }
}

provider "aws" {
  region = "us-east-1"
}

provider "aws" {
  alias  = "second"
  region = "us-west-2"
}

provider "aws" {
  alias  = "third"
  region = "eu-west-1"
}

resource "aws_vpc" "a" {
  cidr_block = "10.0.0.0/16"
}

resource "aws_subnet" "a" {
  vpc_id     = aws_vpc.a.id
  cidr_block = "10.0.1.0/24"
}

resource "aws_security_group" "a" {
  name   = "tfpp-a"
  vpc_id = aws_vpc.a.id
}

# plugin framework
resource "aws_vpc_security_group_ingress_rule" "a" {
  security_group_id = aws_security_group.a.id
  cidr_ipv4         = "10.0.0.0/8"
  ip_protocol       = "tcp"
  from_port         = 443
  to_port           = 443
}

resource "aws_s3_bucket" "b" {
  provider = aws.second
  bucket   = "tfpp-b"
}

resource "aws_iam_role" "b" {
  provider = aws.second
  name     = "tfpp-b"
  assume_role_policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Effect = "Allow", Action = "sts:AssumeRole", Principal = { Service = "lambda.amazonaws.com" } }]
  })
}

resource "aws_cloudwatch_log_group" "b" {
  provider          = aws.second
  name              = "tfpp-b"
  retention_in_days = 7
}

resource "aws_sns_topic" "c" {
  provider = aws.third
  name     = "tfpp-c"
}

resource "aws_sqs_queue" "c" {
  provider = aws.third
  name     = "tfpp-c"
}

# plugin framework
resource "aws_vpc_security_group_egress_rule" "c" {
  provider          = aws.third
  security_group_id = "sg-00000000000000000"
  cidr_ipv4         = "0.0.0.0/0"
  ip_protocol       = "-1"
}

data "aws_caller_identity" "c" {
  provider = aws.third
}
