#!/bin/sh
# 外のコマンドの Expand の例（テスト用）：入力の JSON の now を、dns/record の値に書く。
now=$(tr -d '\n' | sed -n 's/.*"now":"\([^"]*\)".*/\1/p')
printf '{"resources": [{"type": "dns/record", "id": "stamp", "fields": {"value": "%s"}}]}\n' "$now"
