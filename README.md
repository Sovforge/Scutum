<div align="center">
  <img src="./frontend/public/favicon.png" width="128" height="128" alt="Scutum Logo">

# ⚡ **Scutum**
### *Your infrastructure. Your control. No permission required.*

**Secure. Peer-to-peer. Zero cloud dependencies.**  
*A single binary that shields your infrastructure from vendor lock-in and SaaS control planes.*

⭐ **If Scutum is useful to you, star the repo** — it's the easiest way to follow new releases and signal what's worth building next.
</div>

---

> **Scutum replaces fragmented infrastructure tools with a single peer-to-peer control plane for securely connecting and managing infrastructure—without cloud dependencies.**

### Use Scutum if you:

- **Manage fragmented tooling:** You want a single interface for networking, containers, and logs instead of juggling separate dashboards.
- **Operate behind NAT:** You need to connect nodes without exposing ports to the public internet.
- **Require full data sovereignty:** You want to deploy workloads without routing traffic or control data through a third-party SaaS plane.
- **Build at the edge:** You're running on private or high-latency networks that need local autonomy without depending on a cloud control plane.

<details>
<summary><b>📖 Table of Contents</b> (click to expand)</summary>

- [⚡ Quick Start](#-the-2-node-quick-start-under-60-seconds)
- [☸️ Kubernetes / Helm](#%EF%B8%8F-kubernetes--helm)
- [⚙️ Kubernetes Operator](#%EF%B8%8F-kubernetes-operator)
- [🌐 Overview](#-overview)
- [🧩 Core Concepts](#-core-concepts)
- [🏗️ Architecture](#%EF%B8%8F-architecture)
- [🎯 Who is Scutum for?](#-who-is-scutum-for)
- [✨ Key Features](#-key-features)
- [💎 Scutum vs. The World](#-scutum-vs-the-world)
- [🚀 Getting Started](#-getting-started)
  - [Running Outside Docker (Advanced)](#running-outside-docker-advanced)
- [🛡️ The Scutum Advantage](#%EF%B8%8F-the-scutum-advantage)
- [🔗 Hub Federation](#-hub-federation)
- [🏷️ Node Groups and Labels](#%EF%B8%8F-node-groups-and-labels)
- [🅰️ Ansible Inventory](#%F0%9F%85%B0%EF%B8%8F-ansible-inventory)
- [📋 CRA Compliance Report](#-cra-compliance-report)
- [🗝️ Secrets in Deployments](#%EF%B8%8F-secrets-in-deployments)
- [🔔 Webhook Notifications](#-webhook-notifications)
- [🔗 SCIM 2.0 Provisioning](#-scim-20-provisioning)
- [📤 Audit Log Forwarding](#-audit-log-forwarding)
- [🔐 Single Sign-On (SSO)](#-single-sign-on-sso)
- [🔌 Plugin System](#-plugin-system)
- [📡 API Quick Reference](#-api-quick-reference)
- [🏢 Enterprise & Commercial Use](#-enterprise--commercial-use)
- [🛡️ Supply Chain Security](#%EF%B8%8F-supply-chain-security-cra-compliance)
- [💬 Community & Support](#-community--support)
- [📈 Node Scaling Philosophy](#-node-scaling-philosophy)
- [📜 License](#-license)

</details>

---
## ⚡ The 2-Node Quick Start (Under 60 Seconds)

Bridge a VPS and your local machine in under a minute.

### 0. Generate TLS Certificates

Scutum serves its UI and API over HTTPS. Before launching, generate a self-signed certificate for your hub:

```bash
mkdir -p secrets

# CA
openssl genrsa -out secrets/ca.key 4096
openssl req -new -x509 -days 3650 -key secrets/ca.key -out secrets/ca.crt -subj "/CN=scutum-ca"

# Server cert signed by the CA
openssl genrsa -out secrets/server.key 4096
openssl req -new -key secrets/server.key -out secrets/server.csr -subj "/CN=localhost"
openssl x509 -req -days 825 -in secrets/server.csr \
  -CA secrets/ca.crt -CAkey secrets/ca.key -CAcreateserial \
  -extfile <(printf "subjectAltName=DNS:localhost,IP:127.0.0.1") \
  -out secrets/server.crt
rm secrets/server.csr secrets/ca.srl
chmod 600 secrets/*.key
```

> **Tip:** Replace `IP:127.0.0.1` with your VPS's public IP so browsers trust the cert without a warning. For production, use automatic TLS below.

#### Automatic TLS (ACME / Let's Encrypt)

Skip the manual cert generation entirely by setting three environment variables:

```bash
ACME_DOMAIN=scutum.example.com   # your public hostname
ACME_EMAIL=admin@example.com     # used for expiry notifications
# ACME_STAGING=true              # uncomment to use LE staging while testing
```

Scutum will provision and auto-renew a trusted certificate from Let's Encrypt on first start. Port 80 must be reachable from the internet for the HTTP-01 challenge. All plain-HTTP requests are automatically redirected to HTTPS.

To use another ACME CA (ZeroSSL, an internal step-ca or Smallstep server, …) set `ACME_DIRECTORY_URL` to its directory URL, and `ACME_CA_FILE` to a PEM bundle if the CA's own HTTPS certificate isn't publicly trusted. Port 80 must then be reachable from that CA.

---

### 1. Launch the Hub (Public VPS)

```bash
docker run -d \
  --name scutum \
  --network host \
  --cap-add NET_ADMIN \
  --device /dev/net/tun \
  -v scutum_data:/data \
  -v $(pwd)/secrets:/secrets \
  -v /var/run/docker.sock:/var/run/docker.sock:ro \
  --restart unless-stopped \
  -e DATA_DIR=/data \
  -e SECRETS_DIR=/secrets \
  -e PORT=8080 \
  -e CERT_FILE=/secrets/server.crt \
  -e KEY_FILE=/secrets/server.key \
  -e AUDIT_ENABLED=true \
  --health-cmd "curl -fk https://localhost:8080/api/health" \
  --health-interval 30s \
  --health-timeout 5s \
  --health-start-period 10s \
  --health-retries 3 \
  ghcr.io/sovforge/scutum:latest
```

Open the UI in your browser (accept the self-signed cert warning):

```
https://<your-vps-ip>:8080
```

Complete the setup wizard on first launch. It asks for the **setup code** the hub prints in its log at startup (`docker logs scutum`, also in `$SECRETS_DIR/setup-code`): only someone who can see the server's log or files can set it up. At the end it shows the admin's **recovery codes** — save them; they are the only way to reset a forgotten password without another admin.

---

### 2. Start a Remote Node (Your Laptop)

```bash
docker run -d \
  --name scutum-agent \
  --network host \
  --cap-add NET_ADMIN \
  --device /dev/net/tun \
  -v scutum_agent_data:/data \
  -v $(pwd)/secrets:/secrets \
  -v /var/run/docker.sock:/var/run/docker.sock:ro \
  --restart unless-stopped \
  -e DATA_DIR=/data \
  -e SECRETS_DIR=/secrets \
  -e PORT=8081 \
  -e CERT_FILE=/secrets/server.crt \
  -e KEY_FILE=/secrets/server.key \
  ghcr.io/sovforge/scutum:latest
```

Open the agent's setup wizard at `https://<laptop-ip>:8081` and enter the setup code from its log. Leave it on the **Mesh** step for now — it needs values from the hub.

---

### 3. Create a join token (Hub UI)

* Open the **Scutum UI** on your VPS through its public address (`https://<your-vps-ip>:8080`) and go to **Nodes** → **Enroll peer**
* Click **Create join token** and copy the token

The token works once and expires after 24 hours. It carries the hub's WireGuard endpoint and key, the mesh subnet, a free mesh address reserved for the new node, the hub's proxy key, and the fingerprint of the hub's TLS certificate, so the Remote only talks to your hub. Treat it like a password.

---

### 4. Join from the Remote's setup wizard (Laptop)

* Choose **Node role: Remote**
* Paste the token into **Join token**. Every hub field fills in
* Click **Connect to hub**

The Remote sets up its tunnel and enrolls itself with the hub. By default it is trusted straight away. If you turn on **Require approval for new nodes** under **Settings → General → Node Defaults**, it joins as *pending* and gets no tunnel until you click **Approve** on the hub's **Nodes** page.

<details>
<summary>Joining without a token</summary>

Use this if the hub requires client certificates (`CA_CERT_FILE`), which a new Remote can't present.

1. On the hub, open **Nodes** → **Enroll peer** and copy **This hub's public key**, the hub endpoint shown under it (`<your-vps-ip>:51820`) and the **Hub proxy key**.
2. In the Remote's wizard, choose **Node role: Remote** and fill in:
   * **Mesh IP address**: a free address on the hub's subnet, for example `10.100.5.2/24`
   * **Hub endpoint**, **Hub public key** and **Hub proxy key**: the values from step 1
   * **Hub allowed IPs**: the hub's mesh subnet, for example `10.100.5.0/24`
   * **Hub API address**: the hub's mesh IP and API port, for example `10.100.5.1:8080`
3. Click **Connect to hub** and copy the **WireGuard public key** from the summary page.
4. Back on the hub, in **Nodes** → **Enroll peer**, enter that key, an endpoint of `<laptop-ip>:51820` (just a starting value; the hub learns the real one from the Remote's first handshake) and the Remote's mesh IP as a single host, for example `10.100.5.2/32`. Click **Enroll peer**.

</details>

---

### 5. Verify the Mesh

Within a minute the Remote completes a WireGuard handshake with the hub and shows as connected on the **Nodes** page.

---

### ✅ What you now have

* A private encrypted network between your machines — no exposed ports, no third-party control plane
* Docker and Kubernetes actions from the hub UI forwarded to any registered node via `X-Target-Node` header

---

---

## ☸️ Kubernetes / Helm

Scutum ships a production-ready Helm chart that deploys as a **StatefulSet** with two services: a `ClusterIP` for the API/UI and a `LoadBalancer` for the WireGuard UDP port (so remote nodes can reach the mesh hub).

The chart is published with every release to `oci://ghcr.io/sovforge/charts/scutum`, versioned like Scutum itself; each chart version deploys the matching image. It's also in this repository at `helm/scutum`.

### Prerequisites

- Kubernetes 1.27+
- Helm 3.10+
- A LoadBalancer provider **or** use `service.wireguard.type: NodePort` for bare-metal

### Quickstart

```bash
# 1. Install (self-signed TLS cert generated automatically on first start).
#    Add --version X.Y.Z to pin a release; from a checkout, use ./helm/scutum.
helm install scutum oci://ghcr.io/sovforge/charts/scutum \
  --namespace scutum --create-namespace

# 2. Open the UI and complete the setup wizard; it asks for the setup code from
#    `kubectl -n scutum logs scutum-0`. The API Service is ClusterIP
#    by default, so port-forward to it:
kubectl -n scutum port-forward svc/scutum 8080:8080
#    then browse to https://localhost:8080

# 3. Get the WireGuard endpoint remote nodes connect to
kubectl get svc scutum-wireguard -n scutum
```

To add Remotes, their setup must reach the hub's API and WireGuard port. Expose the API (`service.api.type: LoadBalancer` or NodePort, or `gateway.enabled`) and create join tokens from the UI opened at that address — tokens can't point at `localhost`. Join tokens tell Remotes to use the API's host for WireGuard too; when WireGuard has its own load balancer IP or is a NodePort, set `wireguard.publicEndpoint` (e.g. `203.0.113.20:51820`, or `<node-ip>:31820`).

### Common value overrides

```yaml
# values-production.yaml

# Use an existing PostgreSQL database (required for replica count > 1)
database:
  url: "postgres://scutum:password@postgres:5432/scutum"

replicaCount: 3

# Attach to a Gateway API gateway instead of using direct LoadBalancer
gateway:
  enabled: true
  name: prod-gateway
  hostnames:
    - scutum.example.com

# Enable Docker socket mount on nodes that run Docker (not containerd)
docker:
  enabled: true

# Bring your own TLS certificate (e.g. from cert-manager)
tls:
  autoGenerate: false
  existingSecret: scutum-tls  # kubernetes.io/tls secret
```

```bash
helm upgrade --install scutum oci://ghcr.io/sovforge/charts/scutum \
  --namespace scutum --create-namespace \
  -f values-production.yaml
```

### Notes

| Concern | Detail |
|---|---|
| **WireGuard** | Requires `NET_ADMIN` capability and the kernel WireGuard module (built-in since kernel 5.6). The chart adds these automatically. |
| **HA (replicas > 1)** | Requires an external database (`database.url`). SQLite is single-writer only. |
| **Docker features** | Disabled by default. Set `docker.enabled: true` only on nodes where Docker or Podman (not containerd) is the runtime — the socket is mounted as a `hostPath`. For Podman, set `docker.socketPath: /run/podman/podman.sock`. |
| **NAT roaming** | Edge nodes (e.g. laptops) send a WireGuard keepalive to the hub every 25 seconds, so when a node's public IP or NAT mapping changes the hub picks up the new endpoint from the next packet, and the tunnel recovers without a restart. Each edge also registers its endpoint with the hub once at startup. |
| **Hub relay fallback** | Edge nodes connect to each other directly (see [Architecture](#architecture)). For the hub relay to work when a direct path can't be opened, set each edge's hub `AllowedIPs` to the full mesh CIDR. |

### Running the tests

```bash
# Helm render tests (no cluster required)
./helm/scutum/tests/render_test.sh

# Full integration test using kind
./scripts/test-k8s.sh

# Keep the cluster after the test for inspection
./scripts/test-k8s.sh --keep
```

---

## ⚙️ Kubernetes Operator

The Scutum operator manages hub and edge deployments as first-class Kubernetes resources using two CRDs: `ScutumHub` and `ScutumNode`. The hub controller runs the hub as a StatefulSet with its Services, RBAC and a generated TLS certificate, and completes its first-run setup. The node controller joins each edge to the hub with a one-time join token.

### Install the operator

```bash
kubectl apply -f operator/config/crd/
kubectl apply -f operator/config/rbac/
kubectl apply -f operator/config/manager/   # namespace scutum-system, ServiceAccount, Deployment
```

The operator image is `ghcr.io/sovforge/scutum-operator` (amd64 and arm64), published with every release.

### Deploy a hub

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: scutum-admin-creds
  namespace: scutum
stringData:
  username: admin
  password: <at least 12 characters, mixed case, digits and symbols>
---
apiVersion: scutum.io/v1alpha1
kind: ScutumHub
metadata:
  name: hub
  namespace: scutum
spec:
  image: ghcr.io/sovforge/scutum:latest
  adminSecret: scutum-admin-creds   # Secret with keys: username, password
  storage:
    dataSize: 5Gi
  wireGuard:
    port: 51820
    address: 10.100.0.1/24          # the hub's mesh address; the network is the mesh range
```

Once the hub pod is ready, the operator runs its first-run setup with the `adminSecret` credentials, so the hub is usable without opening the setup wizard. Scutum returns its KMS **recovery shares** only once; the operator stores them in the Secret `<hub>-recovery-shares` (any 2 of the 3 recover the master key). That Secret deliberately has no owner reference, so deleting the `ScutumHub` keeps it — copy the shares somewhere safe outside the cluster.

TLS is on by default (a self-signed certificate generated by an init container); set `spec.tls.existingSecret` to use a `kubernetes.io/tls` Secret instead.

### Enroll an edge node

```yaml
apiVersion: scutum.io/v1alpha1
kind: ScutumNode
metadata:
  name: edge-london
  namespace: scutum
spec:
  hubRef:
    name: hub                       # a ScutumHub in the same namespace
  nodeName: edge-london
  image: ghcr.io/sovforge/scutum:latest
```

The operator creates a one-time join token on the hub, starts the edge, and runs its setup with the token: the edge enrolls itself, exchanges WireGuard keys with the hub and gets a mesh address. In-cluster edges reach the hub's WireGuard port through the hub's Service. The edge's recovery shares go to `<node>-recovery-shares`.

### Status fields

Once reconciled, both resources expose status:

```bash
kubectl get scutumhub hub -n scutum -o wide
kubectl get scutumnode edge-london -n scutum -o wide
```

| Resource | Phases |
|---|---|
| `ScutumHub` | `Pending` (StatefulSet not ready) → `Initializing` (running first-run setup) → `Running`, or `Error` |
| `ScutumNode` | `Enrolling` (join token created, edge pod starting) → `Configuring` (edge joined, waiting for the hub to approve it) → `Running`, or `Error` |

---

## 🌐 Overview

Scutum is a decentralized mesh controller designed to form a fully encrypted P2P mesh across your infrastructure. By eliminating SaaS control planes, relays, and telemetry, Scutum ensures that your network management remains private, secure, and entirely under your control.

It is a single statically-linked binary designed for engineers who want to manage their infrastructure, not the tools that manage it.

## 🧩 Core Concepts

- **Hub**: A node with a public IP that every Remote connects to. It introduces Remotes to each other and relays traffic only when two Remotes can't reach each other directly. Any $5/mo VPS works.
- **Remote**: A node (behind NAT/Firewall) that establishes outbound-only connections to a Hub.
- **Mesh**: The WireGuard-based encrypted overlay connecting all nodes.
- **Store**: The encrypted state engine (SQLite/Postgres) residing within your perimeter.
- **Agent**: The background process on each node that reconciles workloads.
- **Enrollment**: Nodes are admitted **manually only**. An admin enrolls each Remote on the hub with its WireGuard public key; the hub assigns the node ID (a UUID) at that point. With **Require approval** on, enrolled nodes also wait for an explicit approval. Nodes are never auto-discovered or auto-trusted.

## 🏗️ Architecture

Scutum turns any set of nodes into an encrypted WireGuard mesh where Remotes talk to each other directly.

**The Hub Requirement:** Remotes only ever dial out, so at least one node (the **Hub**) must have a **publicly accessible IP**. No third-party STUN/TURN service is involved.

**How direct connections are made:**

1. Every Remote opens a WireGuard tunnel to the Hub. The Hub sees the public address and port each Remote's NAT assigned to that tunnel.
2. Every 30 seconds, and immediately when network policies change, the Hub sends each Remote a signed list of the other Remotes: their public key, that observed address, and their mesh IP.
3. Each Remote adds the others as direct WireGuard peers. Both ends send handshakes to each other's observed address at the same time, which opens a path through most home, office and cloud NATs.
4. If a direct peer hasn't completed a handshake within 90 seconds, or its handshake goes stale, the Remote removes it and traffic for that node goes through the Hub again. The direct path is retried every 10 minutes.

`GET /api/mesh/status` shows the current path to each peer (`direct`, `connecting` or `relayed`) on a Remote, and the last push to each Remote on the Hub.

> **Network policies and direct paths:** policies are enforced on the Hub's forwarding path. While any policy is enabled, or default-deny is on, the Hub hands out no direct peers, so all Remote-to-Remote traffic goes through the Hub and every policy applies.

*Multiple Hubs can be designated for High-Availability (HA) mesh coordination.*

```mermaid
graph TD
    subgraph internet["Internet"]
        HUB["Hub Node\n(Public IP - Introductions & relay fallback)"]
    end

    subgraph siteA["Site A (NAT/CGNAT)"]
        RA["Remote A"]
    end

    subgraph siteB["Site B (NAT/CGNAT)"]
        RB["Remote B"]
    end

    UI["Control UI"]

    UI -- "1. Enroll & approve" --> HUB
    RA -- "2. Outbound WireGuard tunnel" --> HUB
    RB -- "2. Outbound WireGuard tunnel" --> HUB
    HUB -. "3. Signed peer list (keys + observed endpoints)" .-> RA
    HUB -. "3. Signed peer list (keys + observed endpoints)" .-> RB
    RA == "4. Direct P2P - WireGuard - E2E Encrypted" ==> RB
```

> Once a direct path is up, data between two Remotes flows straight between them and the Hub is not in the data path. The Hub only carries their traffic when no direct path can be opened (for example, both Remotes behind symmetric NATs) or while network policies are in force.

## 🎯 Who is Scutum for?

- **Security-Conscious Orgs:** Need to meet strict compliance (CRA, HIPAA) without third-party data transit.
- **Infrastructure Engineers:** Tired of SaaS vendor lock-in and "black box" control planes.
- **Edge & IoT Operators:** Need a mesh that functions on private, high-latency, or otherwise constrained networks without a cloud dependency.
- **Consolidated Operators:** Looking for a **"Single Pane of Glass"** experience to manage networking, workloads, and logs without jumping between multiple vendor dashboards.

## ✨ Key Features

- **Multi-Runtime Orchestration**: Native support for managing **Docker** containers and **Kubernetes** pods across the mesh from a single interface.
- **Integrated Management UI**: No separate dashboard or web server to install; the management interface is built directly into the core binary.
- **Secure P2P Mesh**: Uses WireGuard to establish encrypted, high-performance tunnels between all nodes.
- **Zero-Trust Enrollment**: Security is enforced through **explicit manual enrollment**. Nodes are never auto-discovered or auto-trusted.
- **Enterprise Key Management (KMS)**: Secure master keys via HashiCorp Vault, AWS KMS, GCP, or Azure.
- **Emergency Recovery**: Uses **Shamir's Secret Sharing (SSS)** for local KMS to split master keys into multiple recovery shares. A lost key is restored by several [key holders](#restoring-a-lost-kms-key) together — no single person can do it.
- **Database Agnostic**: Supports **SQLite** for the edge (optionally [encrypted at rest](#encrypted-sqlite)), plus **PostgreSQL** and **MySQL** for HA clusters.
- **Forensic Observability**: Native OpenTelemetry integration for live logs, metrics, and distributed traces: requests the hub relays to a node carry a W3C `traceparent` header, so hub and node spans join into one trace in any OTLP backend.
- **Live Terminal**: Web-based `exec` access to both **Docker containers** and **Kubernetes pods**, routed directly through the mesh.

---

### Restoring a lost KMS key

With the local KMS, setup splits the master key into recovery shares (by default 3, any 2 of which rebuild it) and shows them once. Hand them to different people. Everything in the database is sealed with that key, so if the key file (`$SECRETS_DIR/kms.key`) is lost, Scutum doesn't create a new one: it starts in **recovery mode**, where the web UI only shows the key recovery page and the rest of the API answers `503 kms_recovery_required`.

Restoring takes several **key holders**, users with the `recovery:holder` permission (the built-in `key-holder` role; admins have it too). Each signs in on the recovery page with their own username, password and authenticator code, and submits their own share. A holder can submit only one share, and each share only once. When enough different holders have submitted shares to meet the threshold, Scutum rebuilds the key, checks it by decrypting the existing data, writes it back and restarts. If the shares don't rebuild this installation's key, the round is cleared and every holder submits again. Each step is in the audit log (`KMS_RECOVERY_SHARE_SUBMITTED`, `KMS_RECOVERY_SHARE_REJECTED`, `KMS_KEY_RESTORED`).

Afterwards, rotate the key (Settings → Recovery) so the shares used are retired; the new key is written to the key file and new shares are issued. With an encrypted SQLite database (`DB_ENCRYPTION`), the user table is itself sealed by the missing key, so holders are checked (password and permission) only once the key has been rebuilt.

---

## 💎 Scutum vs. The World

Scutum manages Docker/Podman hosts and Kubernetes clusters over its own WireGuard mesh, from a control plane you host. It was built to manage machines **without SSH**, including immutable systems like ZimaOS, where you can't (or shouldn't) log in and change the host. It is a DevSecOps and fleet-management tool: secure access, policies, secrets, audit and compliance for the machines you run, rather than a developer platform. Here is how it compares, including where the alternatives are stronger.

### vs. Portainer
Portainer is the closest match: a web UI for containers and Kubernetes across many machines. It reaches them through an agent port or its Edge agent tunnel. Scutum connects every node over an encrypted WireGuard mesh with NAT traversal, so nothing has to be exposed, and nodes behind NAT can still reach each other. Built in, and not part of Portainer CE: network policies between nodes, KMS-sealed secrets with multi-person key recovery, `secret://` references in deployments, audit forwarding to a SIEM, SCIM provisioning, MFA enforced by the API, and an EU CRA compliance report.

*Where Portainer is ahead:* a more mature and broader UI, Docker Swarm support, app templates, and years of production use with a large community.

### vs. Coolify / Dokploy
These are self-hosted PaaS tools: push to git and get a running app with a domain and TLS. They manage your servers over **SSH as root**. Scutum needs no SSH: each node runs a Scutum Remote and joins the mesh with a one-time token. It is also much lighter. One 123 MB image serves as both hub and Remote and uses about 20 MB of RAM when idle. Coolify's images add up to about 2 GB and it asks for 2 GB of RAM (measured December 2026).

*Where they're ahead:* developer convenience. They build apps from source, set up domains and TLS for your apps through a reverse proxy, and offer one-click databases with backups. Scutum doesn't try to be a PaaS: it deploys images, Compose stacks and Kubernetes manifests that your own pipeline builds, and puts its effort into securing and governing the machines they run on.

### vs. Tailscale / Headscale
Tailscale and Headscale are excellent network overlays, but they stop at the network: deploying workloads, managing secrets and collecting telemetry need other tools. Scutum combines the mesh with deployment, secrets, policies and observability in one control plane you host.

### vs. Manual WireGuard / VPN
A hand-built WireGuard setup is secure, but managing keys, addresses and routes for dozens of nodes is slow and error-prone. Scutum generates and distributes keys and peer configuration, tries direct paths between nodes and falls back to relaying through the hub. Nodes join with **one-time join tokens**. You can require an **admin's approval** before a node gets a tunnel, or **enroll nodes manually** (required when the hub demands client certificates).

### vs. Kubernetes / Nomad
Kubernetes and Nomad are schedulers: they place workloads, move them when a node fails, and balance traffic between replicas. Scutum is not a scheduler. It deploys a workload to the node(s) you or a placement policy choose, at deploy time, and does not move it if that node goes down. In return there is no etcd, control-plane networking or ingress controller to run. For a fleet of independent machines (edge sites, branch offices, homelabs, NAS boxes) that is often all you need. If you already run Kubernetes, Scutum can run inside the cluster (Helm chart or operator) and manage its workloads next to your other machines.

### vs. Cloud-Managed Orchestration (e.g., AWS ECS, Azure Container Apps)
Cloud services are convenient but tie you to a vendor and its control plane, and your operational data lives on its infrastructure. **Scutum keeps the entire control plane inside your perimeter.** It needs no cloud account and no internet connection to run (your workloads and features like ACME or cloud SSO still need whatever access they need), and every log, trace and audit record stays with you.

---

## 🚀 Getting Started

### Prerequisites
- **Docker**: The only requirement for deployment.
- **Public IP**: At least one node (the Hub) requires a public-facing IP to coordinate the mesh. Any minimal VPS ($5/mo DigitalOcean, Hetzner CX11, etc.) is sufficient — the Hub only relays traffic between Remotes that can't connect directly.
- **Kernel Module (Optional)**: For maximum performance, ensure `wireguard` is loaded on the host. If missing, the container automatically installs and configures `wireguard-go` as a fallback.

### Multi-Runtime Workload Deployment
Scutum supports deploying declarative stacks using a **GitOps workflow**. Simply point the control plane to your repository, and the agents will reconcile the state of your **Docker** (Compose-style) and **Kubernetes** (Pod/Manifest) workloads directly through the mesh.

Each source is polled on its interval (and can be triggered by a push webhook), cloned with `git` (included in the image; install it when running Scutum directly on a host), and its manifest applied when it changes. For private HTTPS repositories, set a username and token on the source: they're sent as an HTTP `Authorization` header, never stored in the clone or shown in errors. Each Compose source runs as its own Compose project, `gitops-<first 8 characters of the source ID>`. Only the manifest file is applied, so relative paths inside it (bind mounts, `env_file`, `build`) don't resolve against the repository.

### Workload Placement

Instead of picking a node for every Compose deployment, give the hub a **placement policy** and let it choose. In the UI: **Containers → Deploy → Placement policy**. Via the API: send JSON to `POST /api/docker/deploy-compose`.

```json
{
  "name": "web",
  "compose": "services:\n  web:\n    image: nginx\n",
  "placement": {
    "replicas": 2,
    "require_labels": { "region": "eu" },
    "prefer_labels": { "gpu": "true" },
    "node_types": ["remote"],
    "groups": ["edge"],
    "min_free_cpu_percent": 20,
    "min_free_memory_percent": 20,
    "anti_affinity": ["db"]
  }
}
```

| Rule | Effect |
| :--- | :--- |
| `require_labels` | The node must have every label with exactly this value |
| `prefer_labels` | Each matching label raises the node's score |
| `node_types`, `groups` | Only these node types, or members of these node groups (by name or ID) |
| `min_free_cpu_percent`, `min_free_memory_percent` | Skip nodes with less free capacity, measured when the policy is evaluated |
| `affinity` | Only nodes already running at least one of these workloads |
| `anti_affinity` | Never on nodes running any of these workloads |
| `replicas` | How many nodes to deploy to, one copy each (default 1) |

- **Workload name:** `name` is the workload's name and its Compose project name, which is how affinity rules recognise it on a node.
- **Selection:** among the nodes that match, the hub deploys to the highest-scoring ones. Preferred labels and free capacity count, and a redeploy prefers nodes that already run the workload. Pending and unreachable nodes are skipped.
- **Dry run:** `POST /api/docker/placement/dry-run` takes the same JSON and returns every node as `selected`, `eligible` or `skipped`, with reasons, without deploying.
- **History:** `GET /api/docker/placement/history?workload=web` lists past placements, both deploys and dry runs.

Placement runs on the hub. A raw YAML body to `/docker/deploy-compose` still deploys to one node, as before, and accepts `?project=<name>` to set the Compose project name.

---

### Running Outside Docker (Advanced)

> ⚠️ **This is not the recommended way to run Scutum.** Docker handles all system dependencies, privilege requirements, and networking automatically. Running the binary directly is intended for development or environments where Docker is not available. **Several features may not work** depending on your system configuration.

#### What may not work

| Feature | Requirement | Notes |
| :--- | :--- | :--- |
| **WireGuard mesh** | `wireguard` kernel module or `wireguard-go` installed + root / `CAP_NET_ADMIN` | Without elevated privileges the interface cannot be created |
| **iptables / routing** | Root or `CAP_NET_ADMIN` | Required for mesh traffic to route correctly |
| **Docker / Podman management** | A Docker or Podman API socket accessible to the process | Add your user to the `docker` group, or use rootless Podman's socket (see [Docker and Podman](#docker-and-podman)) |
| **Kubernetes management** | Valid `~/.kube/config` | Must point to a reachable cluster |
| **WireGuard auto-install** | Root + internet access | Falls back gracefully if it cannot install |

#### Prerequisites

- Go 1.26+ and Node 20+ (to build from source)
- `iproute2` and `wireguard-tools` installed on the host
- Root or `CAP_NET_ADMIN` capability if you want the mesh to function

#### Build and run

```bash
# 1. Build the frontend and embed it into the binary
cd frontend
npm install
npm run build
cp -r dist/. ../cmd/api/dist/
cd ..

# 2. Build the Go binary (CGO_ENABLED=0 produces a fully static binary)
CGO_ENABLED=0 go build -ldflags="-s -w" -o scutum ./cmd/api

# 3. Run (root required for WireGuard)
sudo ./scutum
```

The UI will be available at `http://localhost:8080`. On first launch you will be taken through the setup wizard.

Environment variables:

| Variable | Default | Description |
| :--- | :--- | :--- |
| `PORT` | `8080` | HTTP listen port |
| `DATA_DIR` | `./data` (`/data` in the Docker image) | Directory for the SQLite database and persistent state. An install from v0.1.0 or earlier that has `../data` and no `./data` keeps using `../data`, with a warning in the log |
| `SECRETS_DIR` | `./secrets` (`/secrets` in the Docker image) | Directory for TLS keys and KMS configuration. Falls back to an existing `../secrets` the same way as `DATA_DIR` |
| `DATABASE_URL` | *(unset — uses SQLite)* | A path to a SQLite file; PostgreSQL (tested with 17) as `postgres://user:pass@host:5432/scutum?sslmode=disable`; or MySQL (8.0.13+, tested with 8.4) / MariaDB (10.2+) as `mysql://user:pass@tcp(host:3306)/scutum` (a [Go MySQL driver DSN](https://github.com/go-sql-driver/mysql#dsn-data-source-name) after `mysql://`; add `?tls=true` for TLS) |
| `DB_ENCRYPTION` | `false` | Set to `true` to encrypt the SQLite database file at rest (see [Encrypted SQLite](#encrypted-sqlite)) |
| `DOCKER_HOST` | *(auto-detected)* | Container engine API: `unix:///path/to.sock` or `tcp://host:port` (no TLS). See [Docker and Podman](#docker-and-podman) |
| `LOG_LEVEL` | `info` | Log verbosity at startup: `debug`, `info`, `warn`, or `error`. It can also be changed at runtime under **Settings** |
| `CERT_FILE` | `$SECRETS_DIR/server.crt` | Path to the TLS certificate |
| `KEY_FILE` | `$SECRETS_DIR/server.key` | Path to the TLS private key |
| `CA_CERT_FILE` | *(unset)* | Path to a CA certificate to enable mTLS: every client, including the other nodes, must present a certificate from this CA. Nodes present their own `CERT_FILE` when calling each other, so give node certificates both the `serverAuth` and `clientAuth` extended key usages (or none). Node-to-node calls check the chain to this CA but not the host name, since nodes are reached by mesh IP. Join tokens aren't available; enroll Remotes manually |
| `ACME_DOMAIN` | *(unset)* | Enable Let's Encrypt auto-TLS for this domain (disables manual cert) |
| `ACME_EMAIL` | *(unset)* | Contact email for Let's Encrypt expiry notifications |
| `ACME_STAGING` | `false` | Use Let's Encrypt staging environment |
| `ACME_CACHE_DIR` | `$SECRETS_DIR/acme` | Directory for cached ACME certificates |
| `SETUP_CODE` | *(generated)* | One-time code first-run setup requires. By default a random one is generated, printed in the log and stored in `$SECRETS_DIR/setup-code` until setup completes; set it for automated setups |
| `TRUSTED_PROXIES` | *(unset)* | Comma-separated proxy IPs/CIDRs whose `X-Forwarded-For` is believed for rate limiting. Unset: the header is ignored and the connection's address is used |
| `METRICS_TOKEN` | *(unset — public)* | Bearer token required to read `/api/metrics` |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | *(unset)* | Base URL of an OTLP/HTTP collector (e.g. `http://jaeger:4318`). Spans are batched every 5 s and POSTed as JSON to `<endpoint>/v1/traces`; hub and node spans of a relayed request share one trace |
| `WG_PUBLIC_ENDPOINT` | *(API host and WireGuard port)* | `host:port` Remotes dial for WireGuard, put into join tokens. Set it when WireGuard is reachable at a different address or port than the API (separate load balancer, NodePort, port forward) |
| `ACME_DIRECTORY_URL` | *(Let's Encrypt)* | ACME directory of another CA; takes precedence over `ACME_STAGING` |
| `ACME_CA_FILE` | *(unset)* | PEM bundle to trust for the ACME server's HTTPS certificate (private CAs) |
| `AUDIT_ENABLED` | `false` | Set to `true` to enable the security audit log |
| `AUDIT_RETENTION_DAYS` | `365` | Days to retain audit log entries (CRA recommends ≥ 1 year) |
| `HEALER_INTERVAL` | `30s` | How often the mesh healer reconciles peer state (Go duration string) |
| `PLUGINS_DIR` | `$DATA_DIR/plugins` | Directory where uploaded WASM plugins are stored. Before this version it was `/app/plugins`, inside the container, so plugins were lost when the container was recreated: upload them again after upgrading |

### Encrypted SQLite

Secrets (WireGuard keys, HMAC keys, OIDC client secrets, …) are always sealed by the KMS before they are written to any database. With `DB_ENCRYPTION=true`, the SQLite file itself is encrypted as well, so users, nodes, audit logs and the rest of the state can't be read from a copied disk or volume:

- Every page of the database and its journal is encrypted with [Adiantum](https://github.com/ncruces/go-sqlite3/tree/main/vfs/adiantum) (XChaCha12 + AES), using a random 256-bit key.
- The key is stored only sealed by the KMS, in `$SECRETS_DIR/db.key`. When the setup wizard switches the KMS provider, the key is re-sealed with the new one.
- An existing unencrypted database is converted on the first start with `DB_ENCRYPTION=true`. The encrypted copy must pass SQLite's integrity check and hold every row of the original before it replaces it; then the unencrypted file is deleted, so no plaintext copy stays on disk. (A `scutum.db.pre-encryption` left by older versions is deleted the same way on the next start.) Take a backup first if you want to keep an unencrypted copy elsewhere.
- Once `db.key` exists, encryption stays on even if `DB_ENCRYPTION` is unset, so the database never becomes unreadable by accident.
- Backups (`/admin/backups`) copy the encrypted file as is. To restore one you need `db.key` **and** the KMS it was sealed with (for the default local KMS, `$SECRETS_DIR/master.key`). Back up `$SECRETS_DIR` separately from `$DATA_DIR`.
- Restoring a SQLite backup (Settings → Backup, or `POST /admin/backups/{id}/restore`) stages it and applies it on the next start, before the database is opened. Changes made between the restore and the restart are discarded, and the replaced database is kept as `scutum.db.before-restore`.

`DB_ENCRYPTION` applies to SQLite only. For PostgreSQL and MySQL, use the database server's own encryption at rest.

### Docker and Podman

Container management works with **Docker 20.10+** and **Podman 4+** (through Podman's Docker-compatible API). Scutum asks the engine which API versions it supports and uses the newest one both understand, from 1.45 down to 1.41. `GET /api/docker/engine` shows which engine a node uses and the negotiated version, and the engine is logged at startup.

Scutum uses the engine in `DOCKER_HOST` (`unix://` or `tcp://`). Without it, it uses the first of these sockets that exists:

1. `/var/run/docker.sock` (Docker)
2. `/run/podman/podman.sock` (rootful Podman)
3. `$XDG_RUNTIME_DIR/podman/podman.sock` (rootless Podman)
4. `$XDG_RUNTIME_DIR/docker.sock` (rootless Docker)

To use Podman, enable its API socket, then mount it where Scutum looks for the Docker socket, or point `DOCKER_HOST` at it:

```bash
# Rootful Podman
sudo systemctl enable --now podman.socket
docker run ... -v /run/podman/podman.sock:/var/run/docker.sock:ro ...   # or: podman run ...

# Rootless Podman, with Scutum running directly on the host
systemctl --user enable --now podman.socket
```

With Helm, set `docker.socketPath` to the Podman socket on the node (e.g. `/run/podman/podman.sock`).

**Compose deployments** (including GitOps Compose sources) run `docker compose`, `docker-compose` or `podman compose`, whichever is installed, against the same engine. The Scutum image includes Docker Compose (as the standalone `docker-compose`); when running Scutum directly on a host, install one of them.

**Rootless Podman on Ubuntu:** Ubuntu's AppArmor profile for `pasta` (Podman's rootless network helper) blocks the signal Podman sends when it tears down a container's network, so stopping the last running container fails with `rootless netns: kill network process: permission denied` (Scutum works around it for restarts). Allow the signal by adding `signal (receive) peer=podman,` inside the `profile pasta` block of `/etc/apparmor.d/usr.bin.pasta`, then reload it with `sudo apparmor_parser -r /etc/apparmor.d/usr.bin.pasta`.

---

## 🛡️ The Scutum Advantage

| Feature | SaaS / VPN Vendors | **Scutum** |
| :--- | :--- | :--- |
| **Control Plane** | Managed by Vendor (SaaS) | **Owned by You (Local)** |
| **Networking** | Public Relays / Exit Nodes | **Private P2P WireGuard Mesh** |
| **Observability** | Third-party Ingestion | **Local OpenTelemetry Streams** |
| **Dependency** | Internet Required | **No Internet Dependency** |

---

## 🔗 Hub Federation

Connect two independent Scutum hubs over WireGuard. Federation adds the other hub as a peer on `wg0`, allows and routes its mesh CIDR through the tunnel, and restores both after a restart. The federated network may not overlap the hub's own mesh.

```bash
# On hub-A: add hub-B as a federation peer
curl -X POST /api/federation/peers \
  -H "Authorization: Bearer <token>" \
  -d '{
    "name": "hub-b",
    "wg_endpoint": "203.0.113.10:51820",
    "wg_public_key": "<hub-B public key>",
    "mesh_cidr": "10.200.0.0/24"
  }'
# Repeat symmetrically on hub-B pointing at hub-A
```

Once both sides have each other registered, each hub can reach the other mesh (for example, `ping 10.200.0.1` from hub-A). `GET /api/federation/peers` shows each peer's live status from its WireGuard handshake: `pending` (no handshake yet), `connected` (handshake in the last 3 minutes) or `unreachable`.

Nodes behind either hub reach each other too: each hub sends its remotes the federated networks along with the mesh peer list, and they route them through the hub (for example, a remote at `10.100.0.2` can reach one at `10.200.0.2` behind hub-B). Remotes re-apply these routes after a restart, and remove them when the federation peer is deleted. Remotes need to run this version or later to receive them.

---

## 🏷️ Node Groups and Labels

Organise nodes with free-form labels and named groups for targeting bulk operations.

```bash
# Tag a node
curl -X PUT /api/nodes/<id>/labels \
  -H "Authorization: Bearer <token>" \
  -d '{"env":"prod","region":"eu-west"}'

# Create a group and add members
curl -X POST /api/groups -d '{"name":"prod-eu","description":"EU production nodes"}'
curl -X POST /api/groups/<group-id>/members -d '{"node_id":"<node-id>"}'

# List nodes in a group
curl /api/groups/<group-id>/nodes
```

---

## 🅰️ Ansible Inventory

Run your own Ansible playbooks against Scutum-managed nodes, with Scutum as the inventory instead of a hand-maintained `hosts` file. **Scutum does not run playbooks itself:** it only serves the inventory, and Ansible runs on your own control node over your own SSH setup.

- **Endpoint:** `GET /api/ansible/inventory` returns standard dynamic-inventory JSON, with groups plus `_meta.hostvars`. It accepts an API key in `X-API-Key` and needs `nodes:read`.
- **Hosts** are approved nodes. `ansible_host` is the node's **mesh (WireGuard) IP**, never a public address, so the machine running Ansible must be on the mesh.
- **Groups:** `scutum_hubs` and `scutum_remotes` by node type, one per node group (e.g. `edge_devices`), and one per label as `key_value` (e.g. `region_eu`).
- **Host vars:** every label becomes a host var. Labels named `ansible_*`, such as `ansible_user` or `ansible_port`, set how Ansible connects.

**Settings → Ansible** shows the endpoint and the current inventory, creates an API key, and offers the `scutum_inventory.py` script for download (also at `GET /api/ansible/inventory.py`):

```bash
export SCUTUM_API_KEY=<your API key>
export SCUTUM_INSECURE=1   # only for a self-signed hub certificate (or set SCUTUM_CA_FILE)
ansible-inventory -i scutum_inventory.py --graph
ansible-playbook -i scutum_inventory.py site.yml
```

---

## 📋 CRA Compliance Report

Generate a structured compliance report aligned with the **EU Cyber Resilience Act (CRA) 2024/2847**.

```bash
# JSON report (default) — download and archive
curl /api/compliance/report -H "Authorization: Bearer <admin-token>" \
  -o cra-report.json

# CSV audit log export — import into a SIEM or spreadsheet
curl "/api/compliance/report?format=csv" -H "Authorization: Bearer <admin-token>" \
  -o audit-log.csv

# Human-readable text summary
curl "/api/compliance/report?format=text" -H "Authorization: Bearer <admin-token>"
```

The report covers:

| Section | Contents |
|---|---|
| **Users** | All accounts and creation timestamps |
| **Mesh** | Node inventory with type and address |
| **Audit summary** | Event counts by action and outcome, failed logins, permission denials |
| **Security** | Encryption algorithms, auth methods, rate limiting status, audit retention |
| **Key management** | Hub HMAC key and WireGuard config presence |
| **Incidents** | All failed/denied audit events with actor, IP, and path |
## 📈 Metrics (Prometheus / Grafana)

Every node serves Prometheus metrics at `/api/metrics`: requests by method, route pattern and status (`scutum_http_requests_total`), node CPU / memory / disk (`scutum_node_*_percent`), mesh size and health (`scutum_mesh_nodes_total`, `scutum_mesh_nodes_healthy`), sync latency and self-healing checks. The endpoint is public by default; set `METRICS_TOKEN` to require it as a bearer token:

```yaml
# prometheus.yml
scrape_configs:
  - job_name: scutum
    scheme: https
    metrics_path: /api/metrics
    tls_config:
      insecure_skip_verify: true   # or ca_file: for Scutum's certificate
    authorization:
      credentials: <METRICS_TOKEN>
    static_configs:
      - targets: ["scutum.example.com:8080"]
```

A ready-made Grafana dashboard for these metrics is in [`contrib/grafana/scutum-dashboard.json`](contrib/grafana/scutum-dashboard.json) (Dashboards → Import).

---

## 🗝️ Secrets in deployments

Store a value once under **Settings → Secrets** (`POST /api/secrets`, encrypted with the KMS) and reference it as `secret://<name>` anywhere in a Docker Compose file or a Kubernetes manifest. The hub replaces each reference with the real value when it deploys, so the value never has to sit in your repository, your GitOps source or the browser:

```yaml
services:
  app:
    image: ghcr.io/example/app
    environment:
      DB_PASSWORD: secret://db-pass
```

A reference to a secret that doesn't exist fails the deploy (`400`). Every deploy that resolves secrets writes a `SECRET_ACCESSED` audit entry naming them (never the values).

---

## 🔔 Webhook Notifications

Scutum can POST a signed JSON payload to any HTTP endpoint when key mesh events occur. Subscribe to `*` to receive every event.

### Supported events

| Event | Trigger | Payload fields |
|---|---|---|
| `node.enrolled` | A node is added with approval off, or a pending node is approved | `node_id`, `node_name`, `node_type`, `address` |
| `node.offline` | The healer sees a node's WireGuard handshake go stale (older than 3 minutes) | `node_id`, `public_key`, `endpoint` |
| `node.online` | A node reported offline completes a fresh handshake again | `node_id`, `public_key`, `endpoint` |
| `healer.service_restart` | The healer restarts a failing service | `service`, `success`, `error` |
| `audit.critical` | A security-critical action is audited (see below) | `action`, `outcome`, `actor`, `actor_id`, `client_ip`, `path`, `details` |
| `user.created` | A user account is created by an admin, SCIM or a first SSO login | `user_id`, `username`, `source` (`admin`, `scim`, `sso`) |
| `auth.sso_login` | A user signs in through SSO | `user_id`, `username`, `provider` |
| `certificate.expiring` | A TLS certificate is within the expiry warning window (checked daily) | `role`, `subject`, `not_after`, `days_remaining` |
| `alert.fired` | An alert rule starts firing | `rule_id`, `rule_name`, `severity`, `message` |
| `alert.resolved` | A firing alert rule clears | `rule_id`, `rule_name`, `severity` |
| `webhook.test` | You click **Test** on a webhook, or call `POST /api/webhooks/<id>/test` | `message` |

Node state events come from the healer on the node that observes the peer, so a hub reports its remotes, and a remote reports its hub. The first state seen after start-up is not reported, only changes.

These audit actions fire `audit.critical`: `MFA_DISABLED`, `PASSWORD_RESET`, `RECOVERY_CODES_REGENERATED`, `RECOVERY_SHARES_GENERATED`, `RECOVERY_STARTED` / `_COMPLETED` / `_FAILED`, `RECOVERY_REISSUE_STARTED` / `_COMPLETED` / `_FAILED`, `ROLE_CREATED` / `_UPDATED` / `_DELETED`, `USER_DELETED`, `API_KEY_CREATED`, `SECRET_DELETED` and `GITOPS_SYNC_UNAUTHORIZED`.

### Payload format

```json
{
  "type": "node.enrolled",
  "timestamp": "2026-05-29T12:00:00Z",
  "payload": { "node_id": "...", "node_name": "edge-london", "node_type": "remote", "address": "203.0.113.7:8081" }
}
```

### Signature verification

Every delivery includes `X-Scutum-Signature: sha256=<hex>` computed as HMAC-SHA256 of the raw body using the webhook secret. Verify it on your receiver to confirm authenticity.

### Managing webhooks

```bash
# Create a webhook (subscribe to all node events)
curl -X POST /api/webhooks \
  -H "Authorization: Bearer <token>" \
  -d '{"name":"Slack","url":"https://hooks.slack.com/...","secret":"s3cr3t","events":["node.enrolled","node.offline"]}'

# Test delivery immediately
curl -X POST /api/webhooks/<id>/test -H "Authorization: Bearer <token>"
```

---

## 🔗 SCIM 2.0 Provisioning

Scutum implements SCIM 2.0 (RFC 7644) at `/scim/v2/`, enabling automatic user provisioning and deprovisioning from any compatible IdP (Microsoft Entra ID, Okta, JumpCloud).

### Generate a SCIM token

```bash
curl -X POST /api/scim/tokens \
  -H "Authorization: Bearer <admin-jwt>" \
  -d '{"description":"Entra ID provisioning"}'
# Returns: {"id":"...","token":"<raw-token>"}  ← copy the token, it won't be shown again
```

### Configure in Microsoft Entra ID

1. Enterprise Applications → your app → **Provisioning** → **Automatic**
2. **Tenant URL**: `https://scutum.example.com/scim/v2`
3. **Secret token**: the token returned above
4. Save and click **Test Connection**

### Supported operations

| Operation | Behaviour |
|---|---|
| Create user | New account created; random password set (SSO login recommended) |
| Update user | Username and email updated |
| Deactivate (`active: false`) | Account disabled — login rejected |
| Delete user | Account permanently removed |

---

## 📤 Audit Log Forwarding

Forward audit log entries to an external SIEM or log aggregator every 30 seconds.

### Supported formats

| Format | Use case |
|---|---|
| `json` | Generic — works with Elastic, Loki, Splunk HEC, any HTTP receiver |
| `cef` | ArcSight CEF — compatible with IBM QRadar, HP ArcSight |

### Configure a forwarder

```bash
curl -X POST /api/audit/forwarders \
  -H "Authorization: Bearer <admin-jwt>" \
  -d '{"name":"Elastic","url":"https://elastic.example.com/scutum-audit","format":"json"}'
```

Every 30 seconds Scutum POSTs the entries the forwarder has not received yet, oldest first, in batches of up to 500 (`json`: a JSON object with an `events` array; `cef`: one CEF line per entry as `text/plain`). Each entry is sent once. The forwarder's position is stored in the database and only moves on after a `2xx` answer, so entries written while the receiver is down are delivered when it is back. A new forwarder starts with entries written after it was created. Toggle forwarders on/off with `PUT /api/audit/forwarders/{id}` setting `"enabled": false`.

---

## 🔑 Sign-in protection

- **No self-registration.** Accounts are created by an admin (Settings → Users), SCIM, or a first SSO login.
- **Failed logins back off, then lock.** Every 5 failed logins for an account (wrong password or authenticator code, from any address) make it wait — 1 minute, then 5 minutes. The third time, the account is **locked**: it can't sign in by password or SSO, or reset its password. Only an admin can unlock it (Settings → Users → unlock), which sets a new password (generated and shown once, or chosen by the admin). Events: `LOGIN_FAILED`, `ACCOUNT_LOCKED`, `ACCOUNT_UNLOCKED`.
- **SSO follows the same MFA rules.** An account with an authenticator app enabled still enters its code after the identity provider (wrong codes count toward the backoff above). With **Settings → Require MFA** on, an SSO account without one can only set it up before using anything else. Locked accounts and accounts disabled through SCIM are refused.
- **Password reset needs a recovery code.** Forgot password works with one of the account's single-use recovery codes (the first admin gets them at setup; users create theirs under Account → Recovery codes). An authenticator code alone can't reset a password. Without codes, an admin resets it.
- **Rate limits** count requests per client address. Behind a reverse proxy, set `TRUSTED_PROXIES` so the client's address is taken from `X-Forwarded-For`; otherwise that header is ignored (any client could set it).
- **First-run setup needs the setup code** from the instance's log, so nobody else who reaches a fresh instance first can claim it.

---

## 🔐 Single Sign-On (SSO)

Scutum supports OIDC/OAuth2 login via external identity providers. Providers only appear on the login page when they are configured — unconfigured providers are invisible to users.

### Supported providers

| Provider | Protocol | Environment variables |
|---|---|---|
| **Microsoft Entra ID** (Azure AD / Office 365) | OIDC | `SSO_MICROSOFT_CLIENT_ID`, `SSO_MICROSOFT_CLIENT_SECRET`, `SSO_MICROSOFT_TENANT_ID` |
| **GitHub** (github.com or GitHub Enterprise Server) | OAuth2 | `SSO_GITHUB_CLIENT_ID`, `SSO_GITHUB_CLIENT_SECRET`, optional `SSO_GITHUB_URL` (Enterprise Server only, e.g. `https://github.example.com`) |
| **Authentik** | OIDC | `SSO_AUTHENTIK_CLIENT_ID`, `SSO_AUTHENTIK_CLIENT_SECRET`, `SSO_AUTHENTIK_ISSUER_URL` |
| **Keycloak** | OIDC | `SSO_KEYCLOAK_CLIENT_ID`, `SSO_KEYCLOAK_CLIENT_SECRET`, `SSO_KEYCLOAK_ISSUER_URL` |
| **Generic OIDC** | OIDC | `SSO_OIDC_CLIENT_ID`, `SSO_OIDC_CLIENT_SECRET`, `SSO_OIDC_ISSUER_URL`, `SSO_OIDC_NAME` |

### Setup example — Microsoft Entra ID

1. Register an app in [Azure Portal](https://portal.azure.com) → **App registrations → New registration**
2. Set redirect URI to `https://<your-scutum-host>/api/auth/sso/microsoft/callback`
3. Create a client secret under **Certificates & secrets**
4. Set environment variables:

```bash
SSO_MICROSOFT_CLIENT_ID=<Application (client) ID>
SSO_MICROSOFT_CLIENT_SECRET=<client secret value>
SSO_MICROSOFT_TENANT_ID=<Directory (tenant) ID>   # or "common" for any Microsoft account
SSO_REDIRECT_BASE_URL=https://scutum.example.com
```

### Setup example — GitHub

1. Go to **GitHub → Settings → Developer settings → OAuth Apps → New OAuth App**
2. Set **Authorization callback URL** to `https://<your-scutum-host>/api/auth/sso/github/callback`
3. Set environment variables:

```bash
SSO_GITHUB_CLIENT_ID=<Client ID>
SSO_GITHUB_CLIENT_SECRET=<Client secret>
SSO_REDIRECT_BASE_URL=https://scutum.example.com
# GitHub Enterprise Server only:
# SSO_GITHUB_URL=https://github.example.com
```

Scutum asks for the `read:user` and `user:email` scopes, and takes the email from the account's verified addresses only.

### Account linking

On first SSO login, Scutum links the identity to an existing local account with the same email, but **only if the provider says the email is verified**. Otherwise anyone who could put an admin's address on their profile would be signed in as that admin. The verification comes from:

- **GitHub**: the address is marked verified in the account's email settings.
- **Authentik, Keycloak, generic OIDC**: the ID token's `email_verified` claim is `true`.
- **Microsoft Entra ID**: Entra sends no `email_verified`. Add the optional `xms_edov` claim to the ID token (App registration → Token configuration → Add optional claim → ID → `xms_edov`), which is `true` when the email's domain is verified by the user's tenant. Without it, Entra logins don't link to existing accounts.

If the email isn't verified, or no account has it, Scutum creates a new account (adding `-2`, `-3`, … to the username if it's taken). New SSO accounts have **no roles**, so they can't see or change anything until an admin assigns one. Later logins find the account by the provider's subject ID. Successful and failed SSO logins are recorded in the audit log as `LOGIN_SUCCESS` / `LOGIN_FAILED` with `sso_provider`.

> Anyone who can sign in to a configured provider can create a role-less account. On github.com that's any GitHub user, so restrict who can log in to the OAuth app if that matters (for example, an Enterprise Server instance or an OIDC provider in front of GitHub).

---

## 🔌 Plugin System

Scutum keeps the core focused and predictable. Features that are highly environment-specific or niche are handled through the plugin system—so the core stays simple, and you stay flexible.

Scutum includes a secure, capability-scoped **WebAssembly (WASM)** plugin sandbox. Extend the control plane with custom logic, HTTP routes, or automation using TinyGo, Rust, or AssemblyScript.
👉 [Read the Plugin Guide](PluginGuide.md)

---

## 📡 API Quick Reference

All endpoints are served under `/api/`. Requests to authenticated routes require a `Bearer` token or API key in the `Authorization` header.

| Method | Endpoint | Auth | Description |
|--------|----------|------|-------------|
| `GET` | `/health` | — | System heartbeat and uptime |
| `POST` | `/auth/login` | — | Obtain a JWT session token |
| `GET` | `/auth/me` | ✓ | Current user profile |
| `GET` | `/nodes` | ✓ | List registered mesh nodes |
| `GET` | `/ansible/inventory` | ✓ (API key) | Ansible dynamic inventory (`nodes:read`) |
| `GET` | `/ansible/inventory.py` | ✓ | Ansible dynamic-inventory script |
| `POST` | `/nodes` | ✓ admin | Enroll a new node |
| `POST` | `/nodes/join-tokens` | ✓ admin | Create a one-time join token for a new Remote |
| `POST` | `/nodes/join` | token | Redeem a join token (called by the Remote's setup wizard) |
| `POST` | `/network/peer` | ✓ | Add a WireGuard peer to the mesh |
| `GET` | `/network/status` | ✓ | WireGuard interface and peer status |
| `GET` | `/network/mesh-summary` | ✓ | Topology summary for the UI graph |
| `GET` | `/docker/engine` | ✓ | Container engine (Docker or Podman), its version and the negotiated API version |
| `GET` | `/docker/containers` | ✓ | List containers on the target node |
| `POST` | `/docker/deploy` | ✓ | Deploy a container image |
| `POST` | `/docker/deploy-compose` | ✓ | Deploy a Compose stack (YAML to one node, or JSON with a placement policy) |
| `POST` | `/docker/placement/dry-run` | ✓ | Evaluate a placement policy without deploying |
| `GET` | `/docker/placement/history` | ✓ | Placement decisions per workload |
| `GET` | `/docker/containers/{id}/terminal` | ✓ | Open a WebSocket terminal into a container |
| `GET` | `/kubernetes/summary` | ✓ | Cluster resource summary |
| `GET` | `/kubernetes/pods` | ✓ | List pods across all namespaces |
| `GET` | `/k8s/{namespace}/{pod}/terminal` | ✓ | Open a WebSocket terminal into a pod |
| `GET` | `/observability/logs` | ✓ admin | Structured application logs |
| `GET` | `/audit/logs` | ✓ admin | CRA-compliant security audit trail |
| `GET` | `/audit/logs/export` | ✓ admin | Export audit logs as CSV/JSON |
| `POST` | `/plugins/upload` | ✓ admin | Upload and load a WASM plugin |
| `GET` | `/plugins` | ✓ | List loaded plugins |

> Routes that accept an `X-Target-Node` header will proxy the request to the specified mesh node.

---

## 🏢 Enterprise & Commercial Use

Scutum is designed to be a sustainable project. It is **free for personal use, academic institutions, and small businesses** that meet the following criteria:
- **Small Businesses**: Fewer than 100 total employees/contractors and less than $1,000,000 USD total revenue in the prior tax year.
- **Academic Institutions**: Accredited universities and non-profit research organizations are granted full usage rights for educational and research purposes.

**Enterprise Use:** If your organization exceeds these thresholds or requires an enterprise-grade SLA, please contact the maintainers to discuss a commercial license.

---

## 🛡️ Supply Chain Security (CRA Compliance)

In accordance with the **EU Cyber Resilience Act (CRA)**, Scutum provides full transparency into its software supply chain. Every release image carries a **Software Bill of Materials (SBOM)** and a Sigstore-backed **build-provenance attestation** (`gh attestation verify oci://ghcr.io/sovforge/scutum:latest --repo Sovforge/Scutum`).

### SBOM Validation
You can extract and audit the components within the Scutum image using Syft:

```bash
# Generate a human-readable list of dependencies
syft ghcr.io/sovforge/scutum:latest

# Export SBOM in CycloneDX format for compliance tools
syft ghcr.io/sovforge/scutum:latest -o cyclonedx-json > scutum-sbom.json
```

Official images are scanned for vulnerabilities with grype: on every release, where a critical vulnerability with an available fix blocks the release, and again every week against `latest`. Findings are published in the repository's **Security** tab. You can run the same scan locally:
```bash
grype ghcr.io/sovforge/scutum:latest
```

---

## 💬 Community & Support

Scutum is a solo-authored project — all core code is written and maintained by a single developer. There is no contributor team, and pull requests adding features to the core are not accepted at this time.

That said, your input genuinely shapes the roadmap. If there is something you want to see:

- **Feature requests** — Open a GitHub Issue with the `feature request` label. Describe the problem you are solving, not just the solution.
- **Bug reports** — Open a GitHub Issue with steps to reproduce and your environment details.
- **Questions** — Use GitHub Discussions for anything that is not a bug or feature request.

> Scutum is built for the long term. Keeping the core tightly controlled ensures it stays focused, auditable, and secure.

---

## 📈 Node Scaling Philosophy
Scutum does **not** impose artificial node limits—free or commercial. Real-world limits are determined by your hardware capacity and mesh topology complexity. We prefer honesty over marketing slogans.

<div align="center">

### ✨ *Your infrastructure, armored.*

</div>

## 📋 Changelog

For a full list of additions, changes, and fixes across all releases, see [CHANGELOG.md](CHANGELOG.md).

## 📜 License
This project is licensed under the PolyForm Small Business License 1.0.0.

*   **Small Business & Academic Use:** Free for qualifying small businesses and accredited academic institutions.
*   **Enterprise Use:** Requires a separate commercial agreement.

Please see the [LICENSE](LICENSE.md) file for the full legal text.

---
*Scutum — the shield between your infrastructure and everyone else's control plane.*