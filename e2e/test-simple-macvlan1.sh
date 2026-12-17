#!/bin/sh
set -o errexit

export PATH=${PATH}:./bin

manifest=yamls/simple-macvlan1.yml

cleanup() {
	test_status=$?
	cleanup_status=0
	echo "cleanup resources"
	kubectl delete -f "${manifest}" --ignore-not-found --wait=true \
		--request-timeout=30s --timeout=60s || cleanup_status=$?
	if [ "${test_status}" -ne 0 ]; then
		exit "${test_status}"
	fi
	exit "${cleanup_status}"
}

kubectl create -f "${manifest}" --request-timeout=30s
trap cleanup EXIT
kubectl wait --for=condition=ready -l app=macvlan --timeout=300s pod

for pod in macvlan1-worker1 macvlan1-worker2; do
	echo "check ${pod} network-status for net1"
	pod_json=$(kubectl get pod "${pod}" -o json --request-timeout=30s)
	if ! printf '%s\n' "${pod_json}" | jq -e '
		(.metadata.annotations["k8s.v1.cni.cncf.io/network-status"] // "[]")
		| fromjson
		| any(.[]; .interface == "net1")
	' > /dev/null; then
		echo "${pod} is missing net1 in its network-status annotation" >&2
		exit 1
	fi
done

echo "check macvlan1-worker1 interface: net1"
net=$(kubectl exec macvlan1-worker1 -- ip a show dev net1)
if [ $? -eq 0 ];then
	echo "macvlan1-worker1 pod has net1 card"
else
	echo "macvlan1-worker1 pod has no net1 card"
	exit 1
fi

echo "check macvlan1-worker1 interface address: net1"
ipaddr=$(kubectl exec macvlan1-worker1 -- ip -j a show  | jq -r \
	'.[]|select(.ifname =="net1")|.addr_info[]|select(.family=="inet").local')
if [ $ipaddr != "10.1.1.11" ]; then
	echo "macvlan1-worker1 IP address is different: ${ipaddr}"
fi

echo "check macvlan1-worker2 interface: net1"
net2=$(kubectl exec macvlan1-worker2 -- ip a show dev net1)
if [ $? -eq 0  ];then
	echo "macvlan1-worker2 pod has net1 card"
else
	echo "macvlan1-worker2 pod has no net1 card"
	exit 1
fi

echo "check macvlan1-worker2 interface address: net1"
ipaddr=$(kubectl exec macvlan1-worker2 -- ip -j a show  | jq -r \
	'.[]|select(.ifname =="net1")|.addr_info[]|select(.family=="inet").local')
if [ $ipaddr != "10.1.1.12" ]; then
	echo "macvlan1-worker2 IP address is different: ${ipaddr}"
fi
