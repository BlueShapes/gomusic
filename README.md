# gomusic

[![ci](https://github.com/BlueShapes/gomusic/actions/workflows/ci.yml/badge.svg)](https://github.com/BlueShapes/gomusic/actions/workflows/ci.yml)
[![image](https://github.com/BlueShapes/gomusic/actions/workflows/image.yml/badge.svg)](https://github.com/BlueShapes/gomusic/actions/workflows/image.yml)

Discord のボイスチャンネルで音楽を流すボット。**Lavalink を使わず、yt-dlp 一本**で動きます。
Go（[disgo](https://github.com/disgoorg/disgo)）製のシングルバイナリで、コンテナイメージは `ghcr.io/blueshapes/gomusic`。

```bash
git clone git@github.com:BlueShapes/gomusic.git && cd gomusic
go build -o musicord .
./musicord          # config.toml を生成して終了するので、token と guild_ids を書いて再実行
```

## 特徴

- **Lavalink / LavaSrc 不要** — 音源もメタデータも yt-dlp。追加のサーバプロセスは無し
- **ほぼ無変換で再生** — YouTube の bestaudio（48kHz ステレオ opus / 20ms フレーム）を
  `ffmpeg -c:a copy` で ogg に詰め替えるだけ。通常再生の CPU はほぼゼロ、音質劣化もなし
- **音量変更も ffmpeg 不要** — 100% は完全パススルー、それ以外は pion でデコード → ゲイン →
  kazzmir でエンコード（プロセス再起動なしで、次の 20ms フレームから反映）
- **DAVE（E2EE）対応** — 2026 年以降の Discord の必須要件。純 Go の [dave-go](https://github.com/thomas-vilte/dave-go) を使用（cgo 不要）
- **ライブ再生** — yt-dlp がライブと判定した音源を、キャッシュせず FFmpeg から直接再生
- **シークは読み飛ばし** — 実測 30 秒位置へ 2ms
- **マルチアーキイメージ** — `linux/amd64` / `linux/arm64`（node を yt-dlp の JS ランタイムとして同梱）

## 動作要件

| 必要なもの | 備考 |
| --- | --- |
| Go 1.26+ | `dave-go` が要求 |
| yt-dlp | YouTube の JS チャレンジ（EJS）対応版。**JS ランタイム（node 22+）も必要** |
| ffmpeg | libopus 入り。ogg への詰め替えと非 opus ソースの再エンコードに使用 |
| Bot トークン + ギルド ID | Intent: Guilds / GuildVoiceStates |

コンテナで動かす場合は yt-dlp・node・ffmpeg をすべて内包済みなので、上記のインストールは不要です。

## 設定（`config.toml`）

初回起動で既定値の `config.toml` を生成して終了します（トークン未設定のまま起動しないため）。

```toml
[discord]
token = "token is here"          # Bot トークン
guild_ids = []                   # コマンドを登録するギルドID

[yt_dlp]
bin = "yt-dlp"
cookies = ""                     # 任意: cookies.txt
max_playlist = -1                # プレイリスト展開の上限（負値で無制限）
extra_args = ["--no-js-runtimes", "--js-runtimes", "node"]

[audio]
ffmpeg = "ffmpeg"
cache_dir = "cache"              # ogg キャッシュの置き場
max_cache_mb = 4096              # 超過分は古い順に削除
concurrency = 2                  # 同時に走る yt-dlp/ffmpeg の本数
```

無いキーは既定値で補完されます。**環境変数が config.toml より優先**されます:
`DISCORD_TOKEN` / `DISCORD_GUILD_IDS`（カンマ区切り）/ `CACHE_DIR` / `MAX_CACHE_MB` / `CONCURRENCY` / `FFMPEG` / `YTDLP_BIN`

Musicord の設定を移すときは、`[discord]` の `token` と `guildId` をそのまま使えます。
`guild_ids` が併記されていれば、そちらを優先します。`[lavalink]` の設定は読み飛ばします。

プレイリスト展開は既定で無制限です。既存の設定で `max_playlist = 100` などの上限を明示している場合は、その値が適用されます。

## コマンド

| コマンド | 説明 |
| --- | --- |
| `/play <query> [select] [shuffle]` (`/p`) | URL は曲・プレイリスト・配信をキューへ。URL の後に `shuffle` を付けるか `shuffle:true` を指定すると、追加する曲をシャッフル。文字検索は `select:true` で最大5件から選択 |
| `/playset <操作>` (`/ps`) | 自分の再生リストの登録・編集・削除・再生・一覧 |
| `/pause` | 一時停止／再開 |
| `/skip` | 現在の曲をスキップ |
| `/seek <位置>` | `90` / `1:30` / `1:02:03`（絶対指定のみ）|
| `/volume [percent]` | 省略すると現在の音量を表示。0〜200 を指定すると Discord サーバーごとに変更・保存。既定値の100%は無変換 |
| `/nowplaying` (`/np`) | 曲名・再生位置・投稿者・次の曲。ライブ配信は経過時間を表示 |
| `/queue [page]` (`/q`) | 待機中の曲を 10 件ずつ表示。実行者が「前へ」「次へ」でページを移動 |
| `/shuffle` `/clear` `/loop <off\|queue>` | キューの操作 |
| `/join` `/leave` (`/dc` `/stop` ほか) | VC への接続・切断 |
| `/help` `/ping` | クリックできるコマンド一覧・疎通確認 |

再生操作と切断は、実行者が Bot と同じ VC にいるときに使えます。`/play` で再生する曲が見つかると、Bot は先に VC に入り、音源を準備します。
最後の利用者が退出または別の VC に移動すると自動で切断します。次曲がなくても `/skip` は現在の音声を止めます。
録音済みの曲の再生中は、次に待機している録音済みの曲をバックグラウンドで準備します。

Bot のアイコンが赤いときは、YouTube の音源取得チェックが続けて失敗しています。起動時と定期的に公開動画の音源を少量取得し、取得できるようになると緑に戻ります。

### マイ再生リスト

| コマンド | 操作 |
| --- | --- |
| `/ps register name:<名前> url:<URL> [url2:<追加URL>] [shuffle:true]` | 自分の再生リストを登録。各 URL 欄には空白区切りで複数入力できます |
| `/ps edit name:<名前> field:<name\|url\|shuffle> value:<新しい値>` | 名前、URL 一式、シャッフル設定を変更。シャッフル設定の値は `true` または `false` |
| `/ps add name:<名前> url:<URL>` | 曲や再生リストの URL を1件追加 |
| `/ps remove name:<名前> target:<番号またはURL>` | 指定した登録元を1件取り除く。同じ URL が複数ある場合は番号で指定 |
| `/ps delete name:<名前>` | 再生リストの登録を削除 |
| `/ps play name:<名前>` | URL を再取得し、今いるサーバーのキューに追加。登録元をプレビューなしのテキストリンクで表示 |
| `/ps show name:<名前>`（`/ps query`） | 登録元の番号とリンク、シャッフル設定、最後に取得した日時と曲数を表示 |
| `/ps list [page]` | 自分の登録と、最後に取得できた曲数を表示 |

登録は Discord ユーザーごとに保存され、同じ Bot が参加するサーバー間で使えます。
各 URL に追加順の番号が付きます。途中の項目を取り除いた後も、残った項目の番号はそのまま使えます。
再生に使う曲は呼び出すたびに登録 URL から取得します。取得済みの曲一覧は参照用に保存します。

## Docker

```bash
mkdir -p data
docker compose build
docker compose run --rm gomusic   # 初回: data/config.toml を生成して終了
$EDITOR data/config.toml          # token と guild_ids を書く
docker compose up -d
```

状態は `./data` に集約されます（`data/config.toml`、`data/cache/`、`data/state/`）。
保存した音量と再生リストは Bot の再起動後も引き継ぎます。
Linux で uid が 1000 でない場合は `sudo chown -R 1000:1000 data` が必要です。

手元でビルドしたイメージを使う場合は、タグを指定して起動します。

```bash
docker build -t gomusic:local .
docker run -d --name gomusic \
  -v "$PWD/data:/app" --init --restart unless-stopped \
  --memory 1536m gomusic:local
```

## 開発

```bash
go test ./...
go run ./cmd/audioprobe -search "lofi"     # Discord を使わず音声層を検証
go run ./cmd/audioprobe -prepare "<url>"   # キャッシュ生成（DL込み）
go run ./cmd/audioprobe -play cache/<id>.ogg -seek 1m30s
```

詳しい仕様（内部動作・ログ・実測値・制限）は **[docs/index.html](docs/index.html)** にまとめてあります。
依存の帰属は [THIRD-PARTY.md](THIRD-PARTY.md)、ライセンスは [LICENSE](LICENSE)（Apache-2.0）。

ソースのリリースは [release-please](https://github.com/googleapis/release-please) で管理しています。
配布済みのイメージは [GHCR](https://github.com/orgs/BlueShapes/packages/container/package/gomusic) でタグを確認してください。

## 既知の制限

- 録音済みの曲は、キャッシュ生成が完了してから再生を開始します。長尺の曲では待ち時間が長くなります。
- ライブ配信はシークと繰り返し再生に対応していません。配信の検出と取得は yt-dlp の対応状況に依存します。
- キューはメモリ上に保持し、切断や再起動でリセットします。

## ライセンス

Apache-2.0（Copyright 2026 BlueShapes）。同梱・依存ソフトウェアは [THIRD-PARTY.md](THIRD-PARTY.md) を参照。
