# 2026-12-09 安全加固上线清单（marketplace 被 React2Shell 入侵）

> **背景**：`agentfinops-marketplace` 容器（next 15.1.6 + react 19.0.0）被 CVE-2025-55182 / CVE-2025-66478 远程代码执行攻破。攻击者以 `next-server` 为父进程，落地 `/var/tmp/.guard`（伪装成 `[kworker/u16:2]`），再用 `busybox wget` 从 r2.dev 拉取第二阶段载荷。
>
> **禁止**再部署或回滚到旧镜像 `agentfinops-marketplace@sha256:ccf041528fb4…`，也不要再用 `:latest` 标签。

按顺序执行，每完成一项勾一项。`R` 为镜像仓库前缀：

```bash
R=registry.cn-hangzhou.aliyuncs.com/openagentpay
V=0.3.1-sec
```

---

## 0. 阻断项

- [ ] **锁文件还没更新。** `apps/marketplace-web/package-lock.json` 和根目录 `pnpm-lock.yaml` 里仍是 `next 15.1.6` / `react 19.0.0`。Dockerfile 用的是 `npm ci`：锁文件不更新，镜像构建会失败；如果绕过去用旧锁文件，装进去的就是有漏洞的版本。见 1.1。

## 1. 本地（Mac）

### 1.1 更新依赖并验证

```bash
cd ~/aiPoiject/AgentFinOps/apps/marketplace-web
rm -rf node_modules .next
npm install                      # 更新 package-lock.json（Dockerfile 用它）
npm ls next react react-dom      # 期望 next@15.5.29、react@19.2.x、react-dom@19.2.x
cd ../.. && pnpm install         # 同步 workspace 的 pnpm-lock.yaml
cd apps/marketplace-web && npm run typecheck && npm run build
```

- [ ] `npm ls` 显示的版本正确
- [ ] typecheck 和 build 都通过；没有出现 `isrFlushToDisk` 未知配置的警告

### 1.2 提交

本地工作区还有其他改动，所以**按文件名明确添加**，不要用 `git add -A`：

```bash
cd ~/aiPoiject/AgentFinOps
git add apps/marketplace-web/{package.json,package-lock.json,Dockerfile,next.config.mjs,healthcheck.cjs} \
        pnpm-lock.yaml docker-compose.prod.yml docker-compose.caddy.yml .env.example \
        services/gateway/Dockerfile services/gateway/cmd/healthcheck/main.go \
        apps/console/Dockerfile apps/console/healthcheck/main.go \
        infra/firewall/ docs/deployment/2026-12-09-security-rollout.md
git diff --cached --stat         # 确认没有混进 .env、证书或密钥
git commit                       # 粘贴下面的提交说明
```

- [ ] 已提交，暂存区里没有敏感文件

**提交说明：**

```text
security: harden deployment after React2Shell compromise of marketplace

The agentfinops-marketplace container was compromised on 2026-12-09 via
CVE-2025-55182 / CVE-2025-66478 (next 15.1.6 + react 19.0.0) and used to
download a second-stage payload with busybox wget.

marketplace-web
- next 15.1.6 -> 15.5.29, react/react-dom 19.0.0 -> ^19.2.0
- node 20 -> 22 (Brotli2Shell); ISR cache kept in memory (read-only rootfs)
- runtime image without shell/busybox/npm/yarn/apk; node-based healthcheck
- app files owned by root; only .next/cache writable

gateway
- runtime image FROM scratch (static binary, CA certs, tzdata), uid 65532
- golang 1.21 -> 1.27; loopback-only Go healthcheck

console
- nginx 1.25 -> 1.30, node 20 -> 22
- shell entrypoint, busybox, curl, openssl CLI and apk removed
- loopback-only Go healthcheck

docker-compose.caddy.yml (used on the server) / docker-compose.prod.yml
- caddy is the only service publishing ports; postgres on 127.0.0.1
- prod.yml: publish ports on ${PUBLISH_ADDR:-127.0.0.1}; postgres pinned to 127.0.0.1
- split networks: backend (postgres, gateway) / edge (gateway, console,
  marketplace) with fixed bridge name, subnet and IPs
- read_only rootfs, noexec tmpfs, no-new-privileges, cap_drop ALL,
  pids/mem/cpu limits
- BREAKING: POSTGRES_PORT -> POSTGRES_HOST_PORT; new PUBLISH_ADDR, EDGE_NET

infra/firewall
- marketplace-egress.sh + systemd unit: marketplace may only open new
  connections to gateway:8000 (no internet, metadata, host or postgres)

Refs: docs/deployment/2026-12-09-security-rollout.md
```

### 1.3 构建镜像（提交之后再构建，这样版本信息里带的是这次提交号）

```bash
C=$(git rev-parse --short HEAD); D=$(date -u +%FT%TZ)
docker build --platform linux/amd64 --build-arg VERSION=0.3.1 --build-arg COMMIT=$C \
  --build-arg BUILD_DATE=$D -t $R/agentfinops-gateway:$V services/gateway
docker build --platform linux/amd64 -t $R/agentfinops-console:$V apps/console
docker build --platform linux/amd64 -t $R/agentfinops-marketplace:$V apps/marketplace-web
```

### 1.4 镜像验证

在 Mac（arm64）上运行时会提示 `platform … does not match`，可以忽略。

| 检查 | 命令 | 期望结果 | 状态 |
|---|---|---|---|
| 三个镜像都没有 shell | `for i in gateway console marketplace; do docker run --rm --entrypoint /bin/sh $R/agentfinops-$i:$V; done` | 三次都报 `no such file` | gateway、console 已于 12-09 09:32 通过 |
| console 的 nginx 配置 | `docker run --rm --entrypoint nginx $R/agentfinops-console:$V -t` | `syntax is ok` | 已通过 |
| gateway 能启动 | `docker run --rm $R/agentfinops-gateway:$V -version` | 版本号里带提交号 `$C` 和构建时间 | 需重新验证 |
| marketplace 的 Node 版本 | `docker run --rm $R/agentfinops-marketplace:$V node -v` | ≥ v22.23.5 | ☐ |
| marketplace 在只读环境下运行 | 见下方 | healthy，页面返回 200，日志里没有 EROFS | ☐ |

```bash
docker run -d --name mp-test -p 3001:3000 --read-only \
  --tmpfs /tmp:noexec --tmpfs /app/.next/cache:uid=1001,gid=1001 \
  --cap-drop ALL --security-opt no-new-privileges $R/agentfinops-marketplace:$V
sleep 25; docker inspect -f '{{.State.Health.Status}}' mp-test      # healthy
curl -sI http://127.0.0.1:3001/marketplace | head -1                # 200
docker logs mp-test 2>&1 | grep -iE 'EROFS|read-only|error'         # 应无输出
docker rm -f mp-test
```

### 1.5 推送

```bash
for i in gateway console marketplace; do docker push $R/agentfinops-$i:$V; done
for i in gateway console marketplace; do docker inspect -f '{{index .RepoDigests 0}}' $R/agentfinops-$i:$V; done
```

- [ ] 三个镜像都已推送；把 digest 记在这里：
  - gateway：
  - console：
  - marketplace：

---

## 2. 服务器：取证并清除被入侵的容器（部署前做）

```bash
C=agentfinops-marketplace
# compose 会给网络名加项目前缀（如 agentfinops_agentfinops-net），按实际名称逐个断开
for n in $(docker inspect -f '{{range $k,$v := .NetworkSettings.Networks}}{{$k}} {{end}}' $C); do docker network disconnect "$n" $C; done
docker pause $C
mkdir -p ~/ir && cd ~/ir
P=$(pgrep -f '\[kworker/u16:2\]' | head -1); echo "PID=$P"
ls -l /proc/$P/exe; cp /proc/$P/exe ./guard.bin 2>/dev/null; sha256sum guard.bin
ss -tnp | grep -E "pid=$P" > conns.txt                         # 外联的矿池 / C2 地址
docker diff $C > diff.txt
docker logs --timestamps $C > app.log 2>&1                     # 查找带 Next-Action 头的异常 POST
docker cp $C:/var/tmp ./vartmp; docker cp $C:/tmp ./tmp
docker commit $C evidence/marketplace:2026-12-09
docker save evidence/marketplace:2026-12-09 | gzip > marketplace-evidence.tar.gz
docker rm -f $C
```

- [ ] 取证文件已保存到 `~/ir`，并已另外拷贝一份出服务器
- [ ] 旧 marketplace 容器已删除
- [ ] 外联 IP 和 r2.dev 域名已加入安全组 / 防火墙的出方向黑名单

## 3. 服务器：排查宿主机和其他容器

```bash
find / -xdev \( -name '.guard' -o -name '.agsha*' -o -name 'kworkerd*' \) 2>/dev/null
ls -la /tmp /var/tmp /dev/shm
crontab -l; sudo ls /etc/cron.d /var/spool/cron 2>/dev/null
systemctl list-units --type=service --state=running | head -60
cat ~/.ssh/authorized_keys; sudo cat /root/.ssh/authorized_keys
top -b -n1 | head -20                                           # 有没有异常的高 CPU 进程
docker ps -q | xargs -I{} docker top {}                         # 其他容器里有没有异常子进程

# postgres 以前有没有暴露在公网？
grep -E '^POSTGRES_PORT' .env; ss -ltnp | grep 5432
docker logs agentfinops-postgres 2>&1 | grep -iE 'authentication failed|no pg_hba' | tail -20
```

- [ ] 宿主机上没有发现 `.guard`、`kworkerd` 等可疑文件，也没有异常的定时任务、服务或 SSH 公钥
- [ ] 其他容器没有异常进程
- [ ] postgres 端口：以前的 `.env.example` 写的是 `POSTGRES_PORT=5432`，如果服务器 `.env` 照抄了，postgres 一直监听在 **0.0.0.0:5432**。如果是这样，第 7 节里数据库密码的轮换要提到最高优先级，并检查上面认证失败日志里出现的 IP

> 只要宿主机上发现了异常：停止本清单，按整机被入侵处理（另开一台新机器部署、重置所有凭证）。

## 4. 阿里云安全组

- [ ] 入方向：只开放 80/443；22 端口只允许办公网 IP
- [ ] 入方向：关闭 3001、3002、8000、5432 的公网访问。Docker 映射的端口会绕过 ufw/firewalld，只靠主机防火墙挡不住
- [ ] （可选）出方向：拒绝告警里的 IOC 地址

## 5. 服务器：更新代码和配置

```bash
cd /path/to/AgentFinOps && git pull          # 需要拿到新的 compose、infra/firewall、.env.example
ip route; ip addr                            # 确认 10.231.250.0/24 和 VPC/交换机网段不冲突
```

编辑 `.env`：

- [ ] `IMAGE_TAG=0.3.1-sec`
- [ ] 服务器用的是 `docker-compose.caddy.yml`：只有 caddy 对外开放 80/443，其他服务都不映射端口，所以 `PUBLISH_ADDR` 用不到
- [ ] `POSTGRES_PORT` 保持原样（caddy 版本里它只表示端口号，地址固定是 127.0.0.1）
- [ ] `EDGE_NET=10.231.250`（如果网段冲突，换一个，和第 6 节里的值保持一致）
- [ ] `.env` 的权限设为 `chmod 600 .env`

```bash
chmod 644 services/gateway/configs/gateway.example.yaml     # gateway 改用 uid 65532 运行，必须可读
chown 65532:65532 certs/apiclient_key.pem && chmod 400 certs/apiclient_key.pem   # 微信支付私钥：只给 gateway 运行用户读
docker compose -f docker-compose.caddy.yml config --quiet && echo OK
docker compose -f docker-compose.caddy.yml pull
```

- [ ] `config --quiet` 输出 OK，并且镜像都已拉取

## 6. 服务器：安装出站防火墙（要在 compose up 之前）

```bash
sudo install -m 0755 infra/firewall/marketplace-egress.sh /usr/local/sbin/agentfinops-marketplace-egress
sudo install -m 0644 infra/firewall/agentfinops-egress.service /etc/systemd/system/
echo 'EDGE_NET=10.231.250' | sudo tee /etc/default/agentfinops-egress
sudo systemctl daemon-reload && sudo systemctl enable --now agentfinops-egress
sudo agentfinops-marketplace-egress status
```

- [ ] 规则链已创建，并且已挂到 `DOCKER-USER` 和 `INPUT` 上。此时容器还没起来，status 提示 not running 是正常的

## 7. 凭证轮换（和第 8 节的重启一起做）

| 凭证 | 优先级 | 操作 | 影响 |
|---|---|---|---|
| `POSTGRES_PASSWORD` | 高；如果 5432 曾暴露在公网，则最高 | 先进库改密码：`docker exec -it agentfinops-postgres psql -U agentfinops -d agentfinops -c '\password agentfinops'`，**然后**再改 `.env`。只改 `.env` 没用，这个变量只在第一次初始化数据库时生效 | gateway 重启后才会用新密码连库 |
| `AGENTPAY_JWT_SECRET` | 高 | 用 `openssl rand -base64 48` 生成新值，写进 `.env` | 所有已登录用户会被登出 |
| 飞书 / 钉钉 / 企微的签名密钥和回调密钥 | 中 | 先在各平台后台重新生成，再写进 `.env` | 重启前，审批消息可能验签失败 |
| `AGENTPAY_UPSTREAM_MASTER_KEY` | **只有证据表明 gateway 被入侵时才换** | **不要直接替换。** 代码只从 YAML 配置（`upstream_previous_master_keys`）读取旧密钥，环境变量里的旧密钥列表不会生效。直接换掉的话，库里加密存储的上游凭证全部解不开。真要换，需要另做一份生产用的 gateway YAML，同时配置新旧两把密钥，并提升 version | 操作不当会导致上游调用全部失败 |
| 上游服务商的 API Key | 有 gateway 被入侵的证据时 | 到各服务商后台重新生成 | — |
| 宿主机 SSH 密钥、阿里云 AccessKey | 有宿主机被入侵的证据时 | 重新生成，删除旧的 | — |

- [ ] 数据库密码已轮换（先改库、再改 `.env`）
- [ ] JWT 密钥已轮换
- [ ] IM 渠道的密钥已轮换
- [ ] 已确认 master key 是否需要换，并记下结论：

## 8. 服务器：部署

```bash
docker compose -f docker-compose.caddy.yml down            # 网络结构变了，必须先 down。千万不要加 -v
docker compose -f docker-compose.caddy.yml up -d --no-build   # 用推送好的镜像，不在服务器上重新构建
docker compose -f docker-compose.caddy.yml ps              # caddy 运行中，其余 4 个服务都应是 healthy
```

- [ ] 4 个服务都是 healthy

## 9. 上线验证

```bash
sudo agentfinops-marketplace-egress status                # ok: agentfinops-marketplace is 10.231.250.30
ss -ltnp | grep -E ':(3001|3002|8000|5432)\b'             # 只应监听 127.0.0.1 或内网 IP

T="docker run --rm --network container:agentfinops-marketplace alpine wget -qO- -T5"
$T http://gateway:8000/healthz                            # 能通
$T https://example.com                                    # 失败
$T http://100.100.100.200/latest/meta-data/               # 失败（云元数据）
$T http://console:80/                                     # 失败
sudo journalctl -k --since '-5min' | grep AF-MP-EGRESS    # 能看到刚才被拦截的记录

docker run --rm --network container:agentfinops-marketplace alpine nc -zw3 postgres 5432   # 应解析不到主机
curl -sI https://aipmedia.cn/marketplace | head -1         # 200
curl -sI https://console.aipmedia.cn | head -1             # 200
curl -s  https://gate.aipmedia.cn/healthz                  # 正常
```

- [ ] 出站限制生效
- [ ] 端口只监听本机或内网
- [ ] 三个域名都能正常访问；登录控制台、申领试用 Key 的流程都走通
- [ ] 一个小时后 `docker logs` 里没有 `EROFS` 或 `Operation not permitted` 一类的报错

## 10. 回滚预案

- **不能**回滚到旧镜像，也不能回到 `:latest`。只能回退加固配置，镜像一律用 `0.3.1-sec`。
- 某个服务起不来：先看 `docker logs <容器名>`。如果是只读文件系统导致的，先在 compose 里临时注释掉该服务的 `read_only: true`，恢复服务后再补对应的 tmpfs。
- 出站规则误拦了正常流量：`sudo agentfinops-marketplace-egress remove` 可以临时撤掉规则，查清楚后再执行 `apply`。
- 网段冲突：同时修改 `.env` 和 `/etc/default/agentfinops-egress` 里的 `EDGE_NET`，然后依次执行 `systemctl reload agentfinops-egress` 和 compose 的 `down` / `up -d`。
- firewalld 执行 `--reload` 之后，要再执行一次 `systemctl reload agentfinops-egress`。

## 11. 上线后

- [ ] 把 `AF-MP-EGRESS DROP` 日志接进告警。这类日志突然变多，基本就说明有人在利用漏洞
- [ ] 接下来 48 小时关注阿里云安全中心，看还有没有同类告警
- [ ] 订阅 nextjs.org/blog/security。Next.js 15 的安全支持到 **2027-01-31** 结束，需要排期升级到 16.x
- [ ] 每月重新构建一次镜像，拿到 node、nginx、alpine 的安全补丁
- [ ] 取证材料的分析结论和事件时间线写进排查记录
