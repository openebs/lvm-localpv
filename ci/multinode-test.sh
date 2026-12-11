#!/usr/bin/env bash
# Runs the node-pinning e2e specs on a multi-node minikube cluster.
#
# The single-node CI path (make ci) is untouched: this helper is a local,
# opt-in tool. The container build tool is configurable:
#   CONTAINER_TOOL=docker|podman (default: auto-detected, docker preferred)
#   MINIKUBE_PROFILE=lvm-mn (default)
#
# The nodes must be KVM VMs. Container-based nodes share the host kernel's
# loop devices and LVM state, so they cannot provide node-local storage.
set -euo pipefail

PROFILE="${MINIKUBE_PROFILE:-lvm-mn}"
DRIVER="${MINIKUBE_DRIVER:-kvm2}"
K8S_VERSION="${KUBERNETES_VERSION:-v1.34.3}"
KVM_DEVICE="${KVM_DEVICE:-/dev/kvm}"

check_prerequisites() {
	if [ "${DRIVER}" != "kvm2" ]; then
		cat >&2 <<EOF
ERROR: this test supports only the kvm2 driver (got '${DRIVER}').
Container-based minikube nodes share the host kernel and LVM state; the none
driver is single-node. Neither can run this node-local storage test.
EOF
		return 1
	fi
	if [ ! -e "${KVM_DEVICE}" ]; then
		cat >&2 <<EOF
ERROR: KVM is unavailable: ${KVM_DEVICE} does not exist.
Run on a bare-metal host with hardware virtualization, or enable nested
virtualization on the VM. This test needs a separate kernel for each node.
EOF
		return 1
	fi
	if [ ! -r "${KVM_DEVICE}" ] || [ ! -w "${KVM_DEVICE}" ]; then
		cat >&2 <<EOF
ERROR: KVM is unavailable: ${KVM_DEVICE} is not readable and writable by ${USER}.
Grant access and start a new login session:
  sudo usermod -aG kvm,libvirt ${USER}
EOF
		return 1
	fi
}

# Allow the prerequisite check to be sourced and tested without starting a
# cluster. Executing the script still runs the complete test below.
if [ "${BASH_SOURCE[0]}" != "$0" ]; then
	return 0
fi
check_prerequisites

CONTAINER_TOOL="${CONTAINER_TOOL:-}"
if [ -z "${CONTAINER_TOOL}" ]; then
	if command -v docker >/dev/null 2>&1; then CONTAINER_TOOL=docker; else CONTAINER_TOOL=podman; fi
fi

echo "==> Starting minikube: profile=${PROFILE} driver=${DRIVER} nodes=2 k8s=${K8S_VERSION}"
minikube start -p "${PROFILE}" --driver="${DRIVER}" --nodes=2 --force \
	--kubernetes-version="${K8S_VERSION}" --cni=calico --install-addons=false

echo "==> Preparing LVM kernel modules on every node"
for node in $(kubectl get nodes -o name | sed 's|node/||'); do
	minikube -p "${PROFILE}" ssh -n "${node}" -- sudo modprobe dm-snapshot dm_thin_pool
done

echo "==> Building images with ${CONTAINER_TOOL}"
make lvm-driver
IMAGE_TAG=$(awk -F': ' '/^version:/ {print $2}' deploy/helm/charts/Chart.yaml)
IMAGE="docker.io/openebs/lvm-driver:${IMAGE_TAG}"

# lvm-driver: compile binary then build image with the same context as make lvm-driver-image.
cp "bin/lvm-driver/lvm-driver" buildscripts/lvm-driver/
cp LICENSE buildscripts/lvm-driver/
echo "==> Building ${IMAGE}"
"${CONTAINER_TOOL}" build -t "${IMAGE}" buildscripts/lvm-driver/
tmp=$(mktemp -d)
trap 'rm -rf "${tmp}"' EXIT
"${CONTAINER_TOOL}" save "${IMAGE}" -o "${tmp}/image.tar"
# minikube image load distributes the image to every node.
minikube -p "${PROFILE}" image load "${tmp}/image.tar"
rm -rf "${tmp}"
trap - EXIT

echo "==> Installing the chart"
helm upgrade --install lvm-localpv ./deploy/helm/charts -n openebs --create-namespace \
	--set lvmPlugin.image.pullPolicy=Never --set analytics.enabled=false \
	--set 'lvmNode.defaultFormatOptions.ext4=-b 2048' \
	--set 'lvmNode.thinPoolCreateArgs={--chunksize,128k}'
kubectl apply -f deploy/sample/lvmsnapclass.yaml

echo "==> Waiting for the driver to be ready"
kubectl wait --for=condition=ready pod -l role=openebs-lvm -n openebs --timeout=180s

echo "==> Running the node-pinning e2e specs"
export KUBECONFIG="${KUBECONFIG:-${HOME}/.kube/config}"
E2E_NODE_EXEC=minikube MINIKUBE_PROFILE="${PROFILE}" DATA_DIR="${DATA_DIR:-/tmp}" \
	ginkgo -v --focus "node pinning" ./tests/
