# Multus-CNI

[English](README.md) | 简体中文

![multus-cni Logo](https://github.com/k8snetworkplumbingwg/multus-cni/blob/master/docs/images/Multus.png)

[![Build](https://github.com/k8snetworkplumbingwg/multus-cni/actions/workflows/build.yml/badge.svg)](https://github.com/k8snetworkplumbingwg/multus-cni/actions/workflows/build.yml)[![Test](https://github.com/k8snetworkplumbingwg/multus-cni/actions/workflows/test.yml/badge.svg)](https://github.com/k8snetworkplumbingwg/multus-cni/actions/workflows/test.yml)[![Go Report Card](https://goreportcard.com/badge/github.com/k8snetworkplumbingwg/multus-cni)](https://goreportcard.com/report/github.com/k8snetworkplumbingwg/multus-cni)[![Coverage Status](https://coveralls.io/repos/github/k8snetworkplumbingwg/multus-cni/badge.svg)](https://coveralls.io/github/k8snetworkplumbingwg/multus-cni)

Multus CNI 让你可以为 Kubernetes 中的 Pod 挂载多个网络接口。

## 工作原理

Multus CNI 是 Kubernetes 的容器网络接口（CNI）插件，用于为 Pod 挂载多个网络接口。通常，Kubernetes 中每个 Pod 只有一个网络接口（回环接口除外）——有了 Multus，你就可以创建拥有多个接口、连接到多个网络的多宿主 Pod（multi-homed pod）。其实现方式是让 Multus 充当“元插件”（meta-plugin）：一种可以调用多个其他 CNI 插件的 CNI 插件。

Multus CNI 遵循 [Kubernetes Network Custom Resource Definition De-facto Standard](https://docs.google.com/document/d/1Ny03h6IDVy_e_vmElOqR7UdTPAG_RNydhVE1Kx54kFQ/edit) 提供标准化的方法来指定附加网络接口的配置。该标准由 Kubernetes [Network Plumbing Working Group](https://docs.google.com/document/d/1oE93V3SgOGWJ4O1zeD1UmpeToa0ZiiO6LqRAmZBPFWM/edit) 提出。

Multus 是 [Baremetal Container Experience kit](https://networkbuilders.intel.com/network-technologies/container-experience-kits) 中的项目之一。

### 多宿主 Pod

下图展示了 Multus CNI 为 Pod 配置的网络接口。该 Pod 有三个接口：`eth0`、`net0` 和 `net1`。`eth0` 连接 Kubernetes 集群网络，用于与 Kubernetes 服务器/服务（例如 kubernetes api-server、kubelet 等）通信。`net0` 和 `net1` 是附加的网络连接，通过[其他 CNI 插件](https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/network-plugins/)连接到其他网络（例如 vlan/vxlan/ptp）。

![multus-pod-image](docs/images/multus-pod-image.svg)

## 快速安装指南

Multus 的快速安装方式要求你先安装好一个 Kubernetes CNI 插件作为 Pod 到 Pod 之间的网络，我们称之为“默认网络”（每个 Pod 创建时都会带有的网络接口）。Multus 创建的每个网络连接都建立在这个默认网络接口之外。有关安装默认网络 CNI 插件的更多细节，请参考我们的[快速入门指南](docs/quickstart.md)。

要使用最新特性，可以尝试下面的命令：它用 `kubectl` 部署一个 DaemonSet 并安装 thick 版 Multus：

```
kubectl apply -f https://raw.githubusercontent.com/k8snetworkplumbingwg/multus-cni/master/deployments/multus-daemonset-thick.yml
```

这会配置好你的系统，使其可以使用 Multus CNI；但要开始为 Pod 添加额外接口，请参阅我们完整的[快速入门指南](docs/quickstart.md)。

## Thin 插件 vs Thick 插件

从 Multus 4.0 版本开始，我们引入了新的客户端/服务器风格的插件部署方式，称为 ['thick plugin'（厚插件）](docs/thick-plugin.md)；与此相对，之前版本的部署方式现在称为 'thin plugin'（薄插件）。新的 thick 插件包含两个二进制文件：multus-daemon 和 multus-shim CNI 插件。'multus-daemon' 会作为本地代理部署到所有节点上，并支持此前 'thin plugin' 部署所不具备的额外功能（例如 metrics）。由于这些额外功能，'thick plugin' 的代价是比 'thin plugin' 消耗更多资源。

我们建议在大多数环境中使用 thick 插件；但如果你希望运行 thin 插件，或处于资源受限的环境，可以使用：

```
kubectl apply -f https://raw.githubusercontent.com/k8snetworkplumbingwg/multus-cni/master/deployments/multus-daemonset.yml
```

## 其他安装方式

除[快速入门指南](docs/quickstart.md)之外，你还可以：

- 从[发布页面](https://github.com/k8snetworkplumbingwg/multus-cni/releases)下载二进制文件
- 从 [GitHub Container Registry](https://github.com/orgs/k8snetworkplumbingwg/packages/container/package/multus-cni) 获取 Docker 镜像
- 或者自行从源码构建
  - 参见[开发](docs/development.md)

## 完整文档

- [如何使用](docs/how-to-use.md)
- [快速入门指南](docs/quickstart.md)
- [配置](docs/configuration.md)
- [设备资源分配](docs/device-resource-assignment.md)
- [开发与支持信息](docs/development.md)
- [Thick 插件](docs/thick-plugin.md)

## 联系我们

关于 Multus CNI 的任何问题，请提交 GitHub issue，或随时在 [NPWG Slack](https://cloud-native.slack.com/archives/C0C0JJF4U8L) 的 #general 频道提问。
