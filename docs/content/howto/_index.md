---
title: "How-to Guides"
linkTitle: "How-to Guides"
weight: 20
type: docs
cascade:
  type: docs
description: "Task-oriented guides for common operations with the Coraza Kubernetes Operator."
---

How-to guides address specific tasks. Unlike tutorials, they assume you already have a working installation and basic familiarity with the operator. Each guide focuses on a single objective.

## Installation

- [Install on Kubernetes with Helm]({{< relref "install-kubernetes-helm" >}})
- [Install on OpenShift]({{< relref "install-openshift-operatorhub" >}})

## Configuration

- [Creating Firewall Rules]({{< relref "creating-firewall-rules" >}})
- [Deploying a WAF Engine]({{< relref "deploying-waf-engine" >}})
- [Using the OWASP CoreRuleSet]({{< relref "using-coreruleset" >}})
- [Using Data Files with Rules]({{< relref "using-data-files" >}})
- [Configuring Failure Policies]({{< relref "configuring-failure-policies" >}})

## Operations

- [Monitoring WAF Traffic]({{< relref "monitoring-waf-traffic" >}})
- [Monitoring the Operator with Prometheus]({{< relref "monitoring-prometheus" >}})
- [Operator dashboards demo on KIND]({{< relref "observability-demo" >}})
- [Upgrading the Operator]({{< relref "upgrading" >}})
