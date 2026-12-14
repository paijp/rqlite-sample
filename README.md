# rqlite-web-dns-on-vps

rqlite を複数の VPS で冗長化し、1台から始めて台数を増やせる構成のサンプルです。
各ホストには、アプリ(DNS ラウンドロビン)、権威 DNS、rqlite が同居します。
1台のホストに複数のアプリと複数のクラスタを置けます。

> **現状**:3台の VPS で試験した構成です。起動はすべて systemd で自動化しています。
> 例の値は、IP が `192.0.2.x`(文書用のアドレス)、ドメインが `example.org`、ホスト名が `host1`〜`host3` です。
> 自分の値に置き換えて使ってください。スクリプトには `(test version)` と書いたものがあります。
> 実際に運用する前に、自分の環境で試験してください。

## 特徴:ノード間通信(4002)を 443 で受け、公開鍵で相手を確認する

rqlite のノード間通信(raft、tcp/4002)を、ホストの外には 4002 として出しません。
各ホストの Web と同じ **443 番ポート**で受け、**ホストごとの公開鍵(Ed25519)**で相手を確認します。

- 開けるポートは Web と同じ 443 だけです。4002 を外に公開しないので、ファイアウォールの穴を増やしません。
- 相手の確認に CA(証明書の発行機関)を使いません。各ホストは自分の鍵を作り、
  相手ホストの「IP と公開鍵」の一覧(`/etc/rqrelay/peers`)を持ちます。一覧にない相手とはつながりません。
- rqlite 自体は無改造です。rqlite から見ると、普通に相手の `IP:4002` へ接続しているだけです。

### 仕組み

```
 ホストA                                                  ホストB
┌───────────────────────────────┐                ┌───────────────────────────────┐
│ pod(ネットワークなし)          │                │ pod(ネットワークなし)          │
│  rqlite ─→ B:4002 へ接続       │                │  rqlite 127.0.0.1:4002         │
│     │ nft で 127.0.0.1:14002 へ│                │     ↑                           │
│     ↓                          │                │     │ helper が pod 内で接続   │
│  14002(helper が作った待ち受け)│                │                                 │
└─────┼─────────────────────────┘                └─────┼─────────────────────────┘
      │ 待ち受けは unix ソケットで relay に渡してある        │ 接続は unix ソケットで relay に渡される
   relay(一般ユーザー) ── TLS(443)・公開鍵を確認 ──→ nginx(443)→ relay(127.0.0.1:14080)
```

1. **pod**:rqlite はネットワークなし(`--network none`)の pod で動きます。ホストのネットワークには直接出られません。
2. **helper(root)**:pod ごとに、pod の中へ次のものを用意します。
   - 外への tcp/4002 を pod 内の 127.0.0.1:14002 へ転送する nft ルールと経路
   - 14002 の待ち受けソケット
   作った待ち受けは、unix ソケット(`/run/rqrelay/helper.sock`)でファイル記述子として relay に渡します。
   相手側では、relay の依頼で pod 内の 127.0.0.1:4002 へ接続し、その接続を relay に渡します。
   helper は通信の中身には触れません。
3. **relay(一般ユーザー)**:受け取った接続の元の宛先(`SO_ORIGINAL_DST`)から相手ホストの IP を知り、
   その IP の 443 へ TLS で接続します。
   - 自分の鍵の自己署名証明書をクライアント証明書として出します。
   - 相手のサーバ証明書の公開鍵が、一覧にあるその IP の公開鍵と一致するかを確かめます。
   - `GET /rqrelay/<クラスタ名>` と HTTP Upgrade で、相手の relay につなぐよう依頼します。
4. **相手の nginx(443)**:TLS を終端し、クライアント証明書(CA の検証なし)と送信元アドレスを
   ヘッダ(`X-Rqrelay-Cert`、`X-Rqrelay-Addr`)に入れて、127.0.0.1:14080 の relay に渡します。
5. **相手の relay**:送信元 IP に対応する公開鍵と、クライアント証明書の公開鍵が一致したときだけ
   接続を受け入れ、helper 経由で pod 内の 4002 につなぎます。

443 は Web と共用です。nginx は TLS の SNI(既定は `rqrelay`)で、relay 宛ての接続と Web 宛ての接続を振り分けます。

### 外部に依存せずに正しい状態へ戻る

rqlite 同士の通信に使う鍵と証明書は、外部の CA(Let's Encrypt など)に依存しません。
各ホストが自分で作った鍵を、相手ホストの「IP と公開鍵」の一覧で確かめるだけです。

そのため、DNS のゾーンファイルや Web 用の証明書は rqlite(sys クラスタ)で配っていますが、
rqlite 同士の同期そのものは、それらに依存しません。
DNS が引けなくても、Web 用の証明書が期限切れでも、**ホスト間で IP アドレスさえ通れば**
rqlite は同期し、そこから配られるゾーンファイルや証明書も正しい状態に戻ります。

## 構成

```
rqrelay/    ホスト間で rqlite の raft 通信(4002)を運ぶ Go のプログラム(標準ライブラリのみ)
systemd/    systemd のユニット(rqlite はクラスタごとに rqlite@<クラスタ名>)
scripts/    DNS・証明書・peers・rqguard などのスクリプト(下表)
examples/   nginx と各設定ファイルの例
wiolte/     デバイスのサンプル(Wio LTE、SORACOM Beam 経由)
c20rec/     デバイスのサンプル(共有鍵の暗号、平文の HTTP)
```

| ファイル | 役割 |
|---|---|
| `rqrelay/` | `helper`(root)と `relay`(一般ユーザー)の2プロセス。下の「インターフェース」参照 |
| `scripts/mkpod.sh` | rqlite のノード1つを、ネットワークなし(`--network none`)の pod で起動 |
| `scripts/rqsys` | ホストの root から sys クラスタの HTTP API(pod 内の 4001)を呼ぶ |
| `scripts/rqzone-export` | sys クラスタの `zone` と `rr` 表から named のゾーンファイルとゾーン一覧を生成(60秒ごと) |
| `scripts/rqacme-hook` | certbot の DNS-01 用のフック。TXT を sys クラスタに書き、全 NS に反映されるまで待つ。発行した証明書を `cert` 表に保存 |
| `scripts/rqcert-renew` | 期限の近い証明書を、certbot のあるホストのどれか1台が更新する(sys クラスタのリースで1台に絞る。どのホストの `/etc/letsencrypt` にも頼らない) |
| `scripts/rqcert-export` | `cert` 表の証明書を各ホストの `/etc/rqcert/<名前>/` に書き出し、変わったら `RELOAD` を実行 |
| `scripts/rqpeers-export` | (選択、既定は無効)sys クラスタの `peer` 表から、シリアルが新しいときだけ relay の peers を書き出す(30秒ごと) |
| `scripts/rqpeers` | sys クラスタの `peer` 表を編集する(`list`、`add`、`del`) |
| `scripts/rqguard` | アプリ用クラスタ(例:t1)が不健全なとき、Web のポートへの新しい接続に RST を返す。クライアント(ブラウザなど)に次の IP を試させるため |
| `wiolte/` | Wio LTE から SORACOM Beam 経由で t1 に書き込むサンプル(デバイスのスケッチとサーバ側の受け口)。`wiolte/README.md` 参照 |
| `c20rec/` | TLS を使えないデバイス(PIC32MX と WROOM-02)から、共有鍵の暗号で t1 に書き込むサンプル(サーバ側の受け口)。`c20rec/README.md` 参照 |
| `examples/` | nginx の設定例(`nginx-rqrelay.conf`、`nginx-app.conf`)と、各設定ファイルの例(`env-files.txt`) |
| `scripts/rstserver.py` | 試験用。接続のいろいろな段階で RST を返すサーバ |

## インターフェース(rqlite のノード1つあたり)

rqlite は pod の中だけで待ち受け、ホストの外にも中にもポートを公開しません。

| ポートやソケット | 場所 | 使う人 |
|---|---|---|
| 4001(HTTP API) | pod 内の 127.0.0.1 | ホストの root が `nsenter` で pod に入って使う(`rqsys` など) |
| 4002(raft) | pod 内の 127.0.0.1(広告するアドレスは `<ホストの外向き IP>:4002`) | rqlite 同士 |
| 14002 | pod 内 | pod 内から外への tcp/4002 を nft でここへ転送する。helper が待ち受けを作り、relay に渡す |
| `/run/rqrelay/helper.sock` | ホスト(unix ソケット) | helper と relay の連絡用。待ち受けや接続のファイル記述子を受け渡す。データは流れない |
| 443 | ホストの nginx | relay 同士の通信路。TLS の後に HTTP Upgrade。相手はホストごとの Ed25519 鍵(CA なしで固定)と送信元 IP で確認 |
| 127.0.0.1:14080 | ホスト | nginx から relay への受け渡し口(平文の HTTP)。nginx 以外から届かないようにすること |

通信の流れ:

```
ノード間:  pod内 rqlite ─(4002宛を nft で 14002 へ)→ relay ─443/TLS→ 相手の nginx → 相手の relay
           → helper 経由で相手 pod 内の 127.0.0.1:4002
ホストから: root ─nsenter→ pod内 127.0.0.1:4001
```

## クラスタの使い分け

| クラスタ | 用途 |
|---|---|
| sys | DNS のゾーン(`zone`、`rr`)と証明書(`cert`)。全ホストが参加 |
| アプリ用(例:t1) | アプリのデータ。rqguard がこのクラスタの状態を見る |

### 複数のクラスタがある場合の動作

1台のホストに、複数のクラスタのノードを置けます(試験では sys、t1、demo の3つ)。

- **ポッドはクラスタごとに分かれる**:各クラスタのノードは、それぞれ別のポッド(`rq-<クラスタ名>`)で動きます。
  どのポッドの中でも rqlite は 4001 と 4002 で待ち受けますが、ネットワークの名前空間が別なので、ポート番号はぶつかりません。
- **rqrelay はホストに1組だけ**:helper と relay は全クラスタで共用です。helper は `rqcluster=<クラスタ名>` のラベルが付いたポッドを2秒ごとに探し、
  見つかったポッドの中に転送の設定を入れます。そのため、クラスタを足すときに rqrelay を設定し直す必要はありません。
- **unix ソケットは全クラスタで1つ**:helper と relay の連絡に使う `/run/rqrelay/helper.sock` は、クラスタが増えても1つのままです。
  クラスタは、ソケットの名前ではなく、ソケットで送るメッセージの中のクラスタ名(`DIAL <クラスタ名>` など)で区別します。
  そのため、クラスタ名はホストの中で重複しないようにします。使える文字は英小文字、数字、`-` で、32文字までです。
  1台のホストで rqrelay を2組動かすことは想定していません(どうしても動かすなら、helper の `-sock` と relay の `-helper` で別のソケットを指定し、同じクラスタ名のポッドを両方が扱わないようにする必要があります)。
- **通信路はクラスタ名で振り分ける**:相手のホストへは、443 で `GET /rqrelay/<クラスタ名>` を送ります。相手の relay は、同じ名前のポッドの中の 4002 につなぎます。
  相手のホストにそのクラスタのポッドがなければ、そのクラスタの接続だけが失敗し、ほかのクラスタの通信には影響しません。
- **認証はホスト単位**:`/etc/rqrelay/peers` に載っているホストは、そのホストにある**どのクラスタにも**つなげます。クラスタごとに相手を分けたい場合は、別のホスト(または別の鍵)にしてください。
- **過半数はクラスタごとに独立**:どのクラスタも、そのクラスタのノードの過半数で動きます。あるクラスタが止まっても、ほかのクラスタは動き続けます。
  ホストごとに参加するクラスタを変えることもできます(例:sys は全ホスト、アプリ用は一部のホストだけ)。
- **起動もクラスタごと**:`rqlite@<クラスタ名>` を、クラスタごとに有効にします。設定は `/etc/rqlite/<クラスタ名>.env` です。
- **rqguard**:`CLUSTERS` に書いたアプリ用クラスタを見ます。**どれか1つでも**リーダーがいなければ、そのホストの Web のポートに RST を返します。
  今の rqguard はホストに1つで、アプリごとに分けて止めることはできません(1つのアプリのクラスタが止まると、そのホストの Web 全体が RST になります)。

### sys クラスタで配布するもの・しないもの

| 情報 | 配布方法 | 各ホストでの反映 |
|---|---|---|
| DNS のゾーン | sys クラスタ(`zone`、`rr` 表) | `rqzone-export` がゾーンファイルと named のゾーン一覧を書き出す(60秒ごと) |
| 証明書 | sys クラスタ(`cert` 表) | `rqcert-export` が `/etc/rqcert/<名前>/` に書き出し、Web サーバを再読み込みする |
| 「IP と公開鍵」の一覧(`/etc/rqrelay/peers`) | **既定:手で書いて全ホストに配る(ssh、MCP など)**。選択:sys クラスタ(`peer` 表とシリアル) | relay がファイルの変更を検知して読み直す。選択時は `rqpeers-export` がシリアルを比べて書き出す(30秒ごと) |

#### peers の配り方

**既定(推奨、3〜5台程度)**:`/etc/rqrelay/peers` を手で書き、同じファイルを ssh や MCP で全ホストに配ります。
先頭の `# serial N`(`YYYYMMDDnn`)を更新のたびに上げておくと、どのホストのファイルが新しいかを見比べられます。

**選択:sys クラスタで配る**:各ホストで `touch /etc/rqrelay/peers-from-db` とし、`rqpeers-export` を常駐させます。
このファイルがないと `rqpeers-export` は「無効」とログに出してすぐ終了します。以下はこの方式の説明です。


原本は sys クラスタの `peer` 表(`ip`、`pubkey`、`sni`、`note`)とシリアル(`peer_serial`)です。
`rqpeers add/del` は、表の変更とシリアルの加算を1回のトランザクションで行います。
シリアルは zone ファイルと同じ `YYYYMMDDnn` です。

各ホストの `/etc/rqrelay/peers` は先頭に `# serial N` を持ち、`rqpeers-export` が次のように扱います。

| 状況 | 動作 |
|---|---|
| 表のシリアル > ファイルのシリアル | 表の内容で書き直す |
| 表のシリアル ≦ ファイルのシリアル | 何もしない |
| sys クラスタが答えない(ノード停止、リーダー不在) | 何もしない |

- **データベースが動いていないとき**は、表に入れるのと同じ内容をファイルに手で書きます。
  シリアルを表と同じにすれば、次に表が変わったときに自動で上書きされます。
  表より大きくすれば、表のシリアルがそれを超えるまで手書きの内容が守られます
  (表が誤っていてつながらなくなったときの復旧に使う)。
- 表が空のときは書き出しません。
- 表が自分の IP に自分以外の鍵を載せているときは、警告をログに出します
  (ほかのホストがこのホストを拒否するため)。

なお、sys クラスタのノード間通信そのものが peers で相手を確認しているので、
新しいホストは、ほかのホストの peers に載ってからでないと参加できません。

新しいホスト N を足す手順(試験済み):

1. N で鍵を作る(`rqrelay keygen /etc/rqrelay/node.key`、Web 側の証明書は `rqrelay cert`)。
2. N の `/etc/rqrelay/peers` を手で書く。参加先の既存ホストの行と、表と同じシリアルを入れる。
3. N の rqlite を `-join <既存ホスト>:4002` で起動する。参加の試行回数は多めにする
   (例:`-join-attempts 100000 -join-interval 5s`)。
   この時点では既存ホストが N を知らないので、N は参加できず、Web は RST のまま。
4. 既存ホストで `rqpeers add <N の IP> <N の公開鍵> <SNI>` を実行する。
   既存ホストに配られると N が参加して同期し、N のファイルも表の内容で上書きされる。

ホストを外す手順(試験済み):

1. そのホストの rqlite を止める(Web は rqguard により RST になる)。
2. 残りのホストで、各クラスタから外す(`/remove`)。`rqpeers del <IP>` で表から消す。

試験(3台)の結果:

| 手順 | 結果 |
|---|---|
| host3 の rqlite を止める | host3 の Web は RST。host1 と host2 で sys・t1 とも動作継続 |
| host1 で host3 を各クラスタから外し、表から消す | 約20秒で host1 と host2 の peers から host3 が消えた(シリアル 01) |
| host3 を新しい鍵で初期化し、host1 と host2 だけを手書きした peers で起動 | host1 が host3 からの接続を拒否し、host3 は参加できず RST のまま。host3 の手書きファイルは書き換えられなかった |
| host2 で host3 の新しい鍵を表に登録 | 約5秒で host1 と host2 に配られて host3 が参加・同期し、host3 の peers も表の内容(シリアル 02)で上書きされた。全ノード正常、host3 の Web も 200 |

試験中、host3 の relay 用 nginx コンテナを再起動したら、コンテナの IP が変わりました。
コンテナから relay へ通すファイアウォールのルールが古い IP のままになり、一時的に通信できませんでした。
(peers の仕組みとは別の、試験環境の作り方の問題。自動起動の整備で、ルールを IP に依存しない形にする必要がある)

## rqlite ノードの起動(systemd)

`systemd/rqlite@.service` を `/etc/systemd/system/` に置き、クラスタごとに
`/etc/rqlite/<クラスタ名>.env`(例:`systemd/rqlite-example.env`)を書いて
`systemctl enable --now rqlite@<クラスタ名>` で起動します。データは名前付きボリューム `rq-<クラスタ名>-data` に置きます。

- `-join` は、新しいクラスタの最初のノードを除き、**常に**付けます。参加の要請は10秒ごとに無期限に続けます。
  - 参加済みのノードは、参加の要請を続けている間も raft が動くので、分断が解ければそのまま復帰します。
  - 新しいノードは参加できるまで待ち続け、自分だけのクラスタを作りません。
- プロセスが異常終了したときだけ、systemd が再起動します(5秒から始めて最大5分)。

試験(3台)で確かめたこと:

| 試験 | 変更前(参加の試行は数回で終了、自動再起動なし) | 変更後 |
|---|---|---|
| 全台を分断し、分断中に全台の rqlite を再起動、約1分後に分断を解く | `-join` 付きのノードが参加に失敗して終了し、分断が解けても止まったままだった | 全台が動き続け、分断を解いて25秒以内に全ノード正常 |
| 1台を分断し、その1台のデータを消して新しいノードとして起動、約1分後に分断を解く | (未試験) | 10秒ごとに参加を試み続け、分断を解いて8秒で参加・同期した |

**注意(試験中に起きたこと)**:最初は「データがあれば `-join` を付けない」という条件分けにしていました。
しかし参加に失敗した1回目の起動で空の raft の状態が作られ、2回目の起動でそれを「参加済み」と誤判定しました。
`-join` なしで起動した rqlite は自分1台でクラスタを作り、リーダーになりました(スプリットブレイン)。
さらにそのホストの rqguard は、そのクラスタを「正常」と見て Web の遮断を解きました。
このため、終了と再起動で間隔を伸ばす方式はやめ、`-join` を常に付けて無期限に試み続ける形にしています。

## そのほかの自動起動(systemd)

`systemd/` のユニットを `/etc/systemd/system/` に置き、`systemctl enable --now` で有効にします。

| ユニット | 役割 | 設定ファイル |
|---|---|---|
| `rqrelay-helper` | 各 rqlite ポッドの中で 4002 をリレーへ向ける(root) | なし |
| `rqrelay-relay` | 443 でホスト間をつなぐ(ユーザー rqrelay)。helper を再起動すると一緒に再起動 | `/etc/rqrelay/relay.env`:`SELF=<このホストの IP>`、`LISTEN=127.0.0.1:14080` |
| `rqguard` | アプリ用クラスタにリーダーがいない間、Web のポートに RST を返す(Claude の MCP の接続元は常に通す。`MCP4`・`MCP6` で変更可) | `/etc/rqguard.env`:`ALLOW="<相手ホストの IP>, <管理用の接続元>"` |
| `rqzone-export` | sys クラスタからゾーンファイルを書き出す | `/etc/rqlite/rqzone-export.env`(任意) |
| `rqcert-export` | sys クラスタから証明書を書き出し、変わったら `RELOAD` を実行 | `/etc/rqlite/rqcert-export.env`:`RELOAD="systemctl reload nginx"` |
| `rqcert-renew`(timer) | 1日2回。certbot のあるホストのうち、リースを取れた1台が、残り30日を切った証明書を更新する。どのホストでも、残り14日を切ると失敗(`systemctl --failed` に出る) | `/etc/rqlite/rqcert-renew.env`(任意):`EMAIL=`、`RENEW_DAYS=30`、`WARN_DAYS=14`、`LEASE=3600` |
| `rqpeers-export` | (任意)peers を sys クラスタから書き出す。`/etc/rqrelay/peers-from-db` がなければ起動しない | なし |
| `rqrelay-nft` | (必要な場合だけ)下記参照 | `/etc/rqrelay/nft.env` |

**nginx をコンテナで動かし、ファイアウォールが既定で拒否する場合**(`rqrelay-nft`):
nginx からリレーへの接続(`LISTEN`)と、ユーザー rqrelay から相手の 443 への接続を許可するルールが必要です。
コンテナのアドレスは作り直すと変わるため、`rqrelay-nft` が10秒ごとにコンテナのアドレスと peers を調べ、
違っていればルールを入れ替えます(`TABLE="inet filter"`、`WEB=<コンテナ名>`、`LISTEN_IP=<ブリッジのアドレス>`)。
ホストの nginx が `127.0.0.1:14080` へ渡す構成では不要です。

Web コンテナは `podman update --restart always <コンテナ名>` とし、`podman-restart.service` を有効にして起動時に戻します。

試験(3台):全部をこの形に移したあと、**3台を同時に再起動**しました。何も手を加えずに約2分で、
sys・t1 とも全ノード正常、ラウンドロビンの名前と各ノードの名前(3つ)の HTTPS がすべて 200 に戻りました。

## DNS と証明書(sys クラスタ)

権威 DNS(named)のゾーンと、Web の証明書を sys クラスタに置き、各ホストに書き出します。

表(sys クラスタ。`cert` と `peer` はスクリプトが作ります):

```sql
CREATE TABLE zone (name TEXT PRIMARY KEY, serial INTEGER NOT NULL, ttl INTEGER NOT NULL,
  mname TEXT NOT NULL, rname TEXT NOT NULL, refresh INTEGER NOT NULL, retry INTEGER NOT NULL,
  expire INTEGER NOT NULL, minimum INTEGER NOT NULL);
CREATE TABLE rr (id INTEGER PRIMARY KEY, zone TEXT NOT NULL REFERENCES zone(name),
  name TEXT NOT NULL, type TEXT NOT NULL, ttl INTEGER, data TEXT NOT NULL);
```

ゾーンの例(`rqsys execute '[...]'` で入れる):

```sql
INSERT INTO zone VALUES ('example.org', 2026010101, 300, 'ns1.example.org.', 'hostmaster.example.org.', 3600, 600, 604800, 60);
INSERT INTO rr (zone, name, type, data) VALUES
  ('example.org', '@', 'NS', 'ns1.example.org.'), ('example.org', '@', 'NS', 'ns2.example.org.'),
  ('example.org', '@', 'NS', 'ns3.example.org.'),
  ('example.org', 'ns1', 'A', '192.0.2.1'), ('example.org', 'ns2', 'A', '192.0.2.2'), ('example.org', 'ns3', 'A', '192.0.2.3'),
  ('example.org', 'app', 'A', '192.0.2.1'), ('example.org', 'app', 'A', '192.0.2.2'), ('example.org', 'app', 'A', '192.0.2.3'),
  ('example.org', 'n0', 'A', '192.0.2.1'), ('example.org', 'n1', 'A', '192.0.2.2'), ('example.org', 'n2', 'A', '192.0.2.3');
```

- `rr` を変えたら、同じトランザクションで `zone.serial` を上げます(セカンダリを使う場合のため)。
- `rqzone-export` は、`/var/named/rq/` にゾーンファイルを、`/etc/named/rqzones.conf` にゾーン一覧を書きます。
  named.conf に `include "/etc/named/rqzones.conf";` を足してください。`named-checkzone` を通らないゾーンは一覧に載せません。
- `app` の TTL は短く(例:30〜60秒)しておくと、止まったホストを外したときに早く反映されます。

証明書(Let's Encrypt の DNS-01)は、どれか1台で certbot を実行します。TXT は sys クラスタ経由で全ホストの named に配られます。

```sh
certbot certonly --manual --preferred-challenges dns \
  --manual-auth-hook '/usr/local/sbin/rqacme-hook auth' \
  --manual-cleanup-hook '/usr/local/sbin/rqacme-hook cleanup' \
  --deploy-hook '/usr/local/sbin/rqacme-hook deploy' \
  --cert-name app.example.org -d app.example.org -d n0.example.org -d n1.example.org -d n2.example.org
```

発行された証明書と鍵は `cert` 表に入り、各ホストの `rqcert-export` が `/etc/rqcert/app.example.org/` に書き出して nginx を再読み込みします。
### 証明書の更新(`rqcert-renew`)

更新は、certbot の `renew` やそのタイマーではなく、`rqcert-renew.timer` で行います。全ホストで有効にします。

```sh
systemctl enable --now rqcert-renew.timer
rqcert-renew --dry-run                         # certbot のあるホストで:ステージング環境で試す
```

- 更新が必要な証明書を見つけた、certbot のあるホストが、sys クラスタの `cert_lease` 表の1行(リース)を取ります。
  取れたホストだけが更新し、ほかのホストは飛ばします。書き込みには過半数が要るので、2台が同時に取ることはありません。
- 更新が終われば、リースを手放します。取ったホストが途中で止まっても、`LEASE` 秒(既定1時間)で切れて、別のホストが取ります。
- certbot のないホストは何もしません。certbot のあるホストが1台でも動いていれば更新されます。sys クラスタのリーダーがどのホストかには関係ありません。
- 更新する名前は `cert` 表の証明書から読み、certbot のアカウントもなければその場で作ります。
  そのため、最初に発行したホストを外しても更新は続きます。certbot は、できれば2台以上に入れておきます。
- `rqcert-renew` は `--no-autorenew` を付けて発行します。OS の `certbot-renew.timer` は止めずにそのままにします(ホスト自身の証明書、たとえば vps-mcp のものを更新しているため)。このタイマーは、`rqcert-renew` の証明書には手を出しません。
- 期限の近い証明書があると、全ホストで `rqcert-renew.service` が失敗します。更新が止まっていることに気づけます。
- DNS-01 のフック(`rqacme-hook auth`)は、応答する NS がすべて TXT を返すまで待ちます。止まっていて応答しない NS は待ちません。

**試験(3台、1台は certbot なし)**:
- 最初に発行したホストとは別の、certbot の状態を持たないホストで、`--dry-run` と実際の更新の両方が通りました。新しい証明書は表を経由して3台すべてに配られました。
- certbot のないホストが sys のリーダーのまま、3台で同時に `--dry-run` を実行すると、1台だけがリースを取って更新し、もう1台は `lease held by ...: skipping`、certbot のないホストは何もしませんでした。
- 止まったホストがリースを持ったままの状態を作ると、別のホストは期限まで待ち、期限が切れてからリースを取って更新しました。
メモリが 512MB 程度のホストでは、EPEL からの `dnf install certbot` がメモリ不足で止まることがありました。

nginx の設定は `examples/nginx-rqrelay.conf`(ホスト間の通信)と `examples/nginx-app.conf`(アプリ)を参照してください。

## 1台から始める・ホストを足す

ここでは例として、ホストの IP を `192.0.2.1`、`192.0.2.2`、`192.0.2.3` とします。

### 1. ホストにインストールする(どのホストも同じ)

```sh
# root で。podman と golang、git は OS のパッケージから
git clone https://github.com/paijp/rqlite-web-dns-on-vps /usr/local/src/rqlite-web-dns-on-vps
cd /usr/local/src/rqlite-web-dns-on-vps
(cd rqrelay && go build -o /usr/local/bin/rqrelay .)
install -m 0755 scripts/rqsys scripts/rqguard scripts/rqzone-export scripts/rqcert-export \
  scripts/rqcert-renew scripts/rqacme-hook scripts/rqpeers scripts/rqpeers-export scripts/rqrelay-nft /usr/local/sbin/
install -m 0644 systemd/*.service systemd/*.timer /etc/systemd/system/
useradd -r -s /sbin/nologin rqrelay
install -d -m 0750 -g rqrelay /etc/rqrelay
install -d /etc/rqlite
cd /etc/rqrelay
/usr/local/bin/rqrelay keygen node.key      # 表示された公開鍵を控える
/usr/local/bin/rqrelay cert node.key > node.crt
chgrp rqrelay node.key node.crt && chmod 0640 node.key node.crt
```

- `node.key` と `node.crt` は、relay 用の nginx の `ssl_certificate_key`・`ssl_certificate` にも使います(相手はこの鍵を固定して確認します)。
- relay(ユーザー rqrelay)が鍵を読めるよう、`/etc/rqrelay` と `node.key` のグループを rqrelay にします。
  **試験で、これを忘れて relay が `permission denied` で起動しなかった**ことがあります。
- `sudo` では `/usr/local/bin` がパスに入らないことがあります。上の例はフルパスで書いています。

続けて、`/etc/rqrelay/relay.env`、`/etc/rqguard.env`、`/etc/rqlite/rqcert-export.env`(必要なら `/etc/rqrelay/nft.env`)を書きます(「そのほかの自動起動」参照)。

### 2. 1台目:クラスタを作る

`/etc/rqrelay/peers` には自分の行だけを書き、`JOIN` を**空**にしてノードを起動します。

```sh
cat > /etc/rqlite/sys.env <<E
NODE_ID=host1
ADV=192.0.2.1
JOIN=
IMAGE=docker.io/rqlite/rqlite@sha256:...
E
systemctl enable --now rqrelay-helper rqrelay-relay rqlite@sys
```

`JOIN` が空で起動できるのは、そのクラスタの最初のノードを作るときだけです(空のデータで起動すると、自分1台のクラスタを作るため)。
2台目以降を足したら、1台目の `JOIN` にもほかのノードを書いておきます。

### 3. 2台目以降:ホストを足す

1. 新しいホストで「1. インストール」を行い、公開鍵を控える。
2. **全ホスト**の `/etc/rqrelay/peers` に新しいホストの行(`IP 公開鍵 [SNI]`)を足し、新しいホストにも同じファイルを置く。
   relay は変更を自動で読み直します。
3. 新しいホストで `JOIN` に既存ノードを書いて起動する(`JOIN=192.0.2.1:4002,192.0.2.2:4002`)。

### vps-mcp(full 版)と同じホストに入れる場合

[vps-mcp](https://github.com/paijp/vps-mcp) の full 版を入れたホスト(Rocky Linux 10、メモリ 450MB)に入れて、既存の2台に参加させました。
full 版の nginx・BIND・certbot はそのまま使えます。次の点に注意してください。

- **追加で入れるもの**:`dnf install -y podman bind-utils`(Go と certbot は full 版が入れます)。
- **nginx**:`examples/nginx-rqrelay.conf` を `/etc/nginx/conf.d/` に置くだけで動きます。
  ただし、ファイル名の順で `rqrelay.conf` が `vps-mcp.conf` より先に読まれ、SNI のない接続の既定のサーバーになります(MCP は SNI 付きなので影響はありません)。
- **BIND**:`/etc/named.conf` の最後に `include "/etc/named/rqzones.conf";` を足します。
  full 版の `make …setupdone` をやり直すと `named.conf` が書き直されるので、そのときは足し直してください。
  sys クラスタで配るゾーンは、full 版のドメインのゾーンとは別の名前にします(同じ名前を両方で持つと named が起動しません)。
- **certbot**:full 版は `certbot-renew.timer` で自分の証明書を更新しています。このタイマーは止めません。
  `rqcert-renew` は `--no-autorenew` で発行するので、両者は干渉しません(full 版の証明書の `certbot renew --dry-run` と `rqcert-renew --dry-run` の両方が通りました)。
- **rqguard と MCP**:rqguard は 443 全体に RST を返しますが、Claude の接続元(Anthropic が公開している範囲、
  `MCP4=160.79.104.0/21`、`MCP6=2607:6bc0::/48`)は常に通します。ブロック中も MCP は使えます。
  試験:試験用の接続元を `MCP4` に入れると、ブロック中も MCP に接続できました。既定の範囲では、範囲外からの接続は切れ、戻すと回復しました。
  公開範囲が変わったら `/etc/rqguard.env` の `MCP4`・`MCP6` で上書きします。
- **週1回の再起動**(`vps-mcp-reboot.timer`、日曜 4:00 ± 10分):全ホストが同時に再起動すると、数分間過半数が欠けます。
  ホストごとに `systemctl edit vps-mcp-reboot.timer` で `OnCalendar` をずらしてください(例:1台目は日曜、2台目は月曜)。
- **メモリ**:sys と t1 の2つのクラスタで、使用 約220MB、full 版が作る swap(約1.2GB)を少し使う程度でした。
  dnf の実行中は余裕がなくなります。1GB 以上を勧めます。

### 4. ホストを外す・入れ直す

1. 残るホストのどれかで、そのノードをクラスタから外す:pod 内の `DELETE /remove`、本文 `{"id":"<NODE_ID>"}`。
2. 外したホストの行を各ホストの peers から消す(入れ直すなら、新しい公開鍵に書き換える)。
3. 入れ直すなら、データ(`rq-<クラスタ名>-data` ボリューム)を消してから 3. と同じ手順で起動する。

### 試験(3台)

**接続相手の確認(鍵の固定)**:ホストの1台から、別のホストの relay に次の接続を試しました。
| 接続 | 結果 |
|---|---|
| 自分の証明書(正しい組み合わせ) | 101(接続) |
| クライアント証明書なし | 403 |
| **別のノードの証明書と鍵**を、自分のアドレスから | 403(relay が `refused`) |
| peers にない新しい鍵 | 403 |
| 新しい鍵 + `X-Rqrelay-Cert` ヘッダーの偽装 | 403(nginx がヘッダーを上書き) |
| 正しい証明書を、peers にないアドレスから | 403 |
| 出る側:peers の相手の鍵を別のノードのものに書き換え | 接続しない(`peer key mismatch`) |


| 試験 | 結果 |
|---|---|
| 新しいクラスタ demo を host2 1台で作り、書き込む | 1台でリーダーになり、書き込めた |
| host3 を足して2台に | 参加・同期した。host3(フォロワー)からの書き込みもリーダーへ転送された |
| 2台のうち host3 を止める | 書き込めない(`leader not found`)。2台では1台も止められないことを確認 |
| host1 を足して3台に。最初の host2 の `JOIN` をほかの2台に変えてから host2 を止める | 書き込めた。host2 を起動し直すと最新の内容に追いついた |
| host2 を sys・t1・demo から外し、rqrelay・スクリプト・ユニット・鍵・データ・ユーザーをすべて消して、公開リポジトリから入れ直す(新しい鍵、peers は手で配布) | 3クラスタとも参加・同期し(sys の rr 29行も一致)、Web も 200 に戻った。relay 用コンテナを再起動してアドレスが変わったが、`rqrelay-nft` が自動でルールを直した |

## これからの検討

- **止まったホストを DNS から外す**:今は手で `rr` から消します。
  クライアントは、止まったホストに当たると、別のアドレスを試すか(ブラウザ)、送り直します(デバイスのサンプル)。
  SORACOM Beam は止まったホストに当たっても別のアドレスを試さず、502 を返します。どちらの場合も、外せば、そもそも当たらなくなります。
  自動で外すなら、外す判断を1か所(sys クラスタのリーダーなど)で行い、過半数が残る範囲に限るなど、誤って全部を外さない仕組みが必要です。
- **ホストが壊れたとき**:まずそのホストを `rr` の `app` から外し(ラウンドロビンから外す)、次に ssh でそのホストの rqguard を止めて、MCP で入って直します。
  ネットワークの分断なら MCP も ssh も届かない可能性が高く、最後の手段は ssh です。
- **バックアップ**:投票しない(non-voter)ノードを参加させ、そこでバックアップを取る想定です。投票しないので、止まっても過半数に影響しません。
- **証明書の秘密鍵がデータベースに入っている**:`cert` 表には Web の証明書の秘密鍵が入っています。
  sys クラスタの全ノードとそのバックアップに鍵があることになります。
  sys に参加させるホストと、バックアップの置き場所は、鍵を置いてよい場所に限ってください。
  ホスト間の通信路(rqrelay)は暗号化されていますが、各ホストのディスク上では暗号化していません。
- **rqguard はホスト単位**:1つのアプリのクラスタが止まると、そのホストの Web 全体が RST になります。アプリごとに分けるのはこれからです。
