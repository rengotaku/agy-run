# ADR 索引

<!-- generate-adr-index.zsh による自動生成。手で編集しない -->

| ADR | タイトル | status | date | 要旨 |
|---|---|---|---|---|
| [1](0001-failure-detection-strength-by-evidence.md) | 失敗の検出は証拠の決定性で強さを分ける | accepted | 2026-08-23 | ログの文字列マッチによる判定は warnings に留め、決定論的に判定できるものだけ exit code を割り当てる。 |
| [2](0002-auth-required-detected-from-agy-state-log.md) | 非対話実行での OAuth 要求は agy の状態遷移ログから検知して kill する（auth_required / exit 45） | accepted | 2026-09-08 | keyring に届かず interactive OAuth へ落ちた agy は print-timeout まで待つだけになる。agy 自身が書くソース位置タグ付きの状態遷移行を watchdog で検知し、本文 0 バイトを条件に kill して exit 45 を返す。起動前の D-Bus 到達性判定は false BLOCK と fail-open を同時に増やすため採らない。 |
| [3](0003-print-timeout-detected-from-agy-log.md) | agy の print timeout をログから検知して exit 46 で返す（print_timeout） | accepted | 2026-10-21 | agy の --print-timeout による時間切れが exit 0 で成功と誤認されていた。poll.go の固定行をソース位置タグ付きで判定し、新設の exit 46 (print_timeout) を返す。本文と conversation_id は残して -C での継続を可能にし、-m フォールバックや wait-quota は起動しない。 |
| [4](0004-stall-warning-limited-to-artifact-tools.md) | 空転の警告を成果物ツールに限る | accepted | 2026-10-21 | warnings に出る同一ツールの空転警告がコーディング作業の通常呼び出しで多発（869 run 中 185 件・21%）し警告として機能していなかった。警告の対象を成果物を作るツール（generate_image）に限定し、非成果物ツールの呼び出しは連続を途切れさせる扱いとする。閾値と画像成果物 0 件の条件は維持する。 |
| [5](0005-sandbox-network-isolation.md) | sandbox のネットワークを分け、外への通信は unix ソケットの中継と橋渡しだけを通す | accepted | 2026-12-26 | -d の sandbox から同じ PC の localhost / 私設ネットワークのサービスに届く経路を閉じるため、--share-net を外して専用ネットワークに閉じ込め、外への通信を unix ソケットの中継と固定パスで起動する隠しサブコマンドの橋渡しだけに通す。中継は名前解決後のアドレスで判定し、ローカル・私設・自身のサブネット宛てを HTTP 403 と blocked_local で断り、AGY_RUN_SANDBOX_ALLOW_LOCAL で必要なポートや名前だけを許可する。AGY_RUN_SANDBOX_NET=host は警告付きの逃げ道として残す。 |
| [6](0006-carryover-conversation.md) | 間隔と文脈が閾値を超えた -C は引き継ぎ資料を付けて新しい会話で始める | accepted | 2026-12-30 | -C で長く放置しかつ文脈が大きい会話をそのまま続けると、古い文脈を毎回持ち込んで消費が増える。最後のモデル呼び出しからの空き時間と文脈トークンの両方が閾値を超えたら、transcript_full.jsonl から依頼・最後の回答・読んだファイルを handoff 資料に書き、プロンプトには前置きと今回の依頼だけを入れて新しい会話で始める。判定は起動直前に毎回行い、一度切り替えたら実行中は元の会話に戻らない。 |
