# Upgrade Tests

## Prerequisites
* OLM must be installed
* tempo-operator must not be installed
* catalog image of the current sources must be available at `localregistry:5000/tempo-operator-catalog:v100.0.0`

## Test Steps
* setup old and new catalog
* install operator in `chainsaw-operator-upgrade` namespace
* install Tempo in random `chainsaw-*` namespace
* generate and verify traces
* switch catalog to new catalog
* assert operator got upgraded
* verify traces are still there

## Running the upgrade test with minikube
```
minikube start
make olm-install

export IMG_PREFIX=docker.io/${USER}  # specify a container registry with push permissions
export OPERATOR_VERSION=100.0.0
kubectl wait --for=create packagemanifest/tempo-operator -n olm --timeout=5m
export LATEST_VERSION=v$(kubectl get packagemanifest tempo-operator -n olm -o jsonpath='{.status.channels[?(@.name=="alpha")].currentCSVDesc.version}')
export BUNDLE_IMGS=ghcr.io/grafana-community/tempo-operator/tempo-operator-bundle:${LATEST_VERSION},${IMG_PREFIX}/tempo-operator-bundle:v${OPERATOR_VERSION}
make bundle docker-build docker-push bundle-build bundle-push catalog-build catalog-push

sed -i "s@localregistry:5000@${IMG_PREFIX}@g" tests/e2e-upgrade/upgrade/10-setup-olm.yaml
chainsaw test --test-dir ./tests/e2e-upgrade --skip-delete
```
