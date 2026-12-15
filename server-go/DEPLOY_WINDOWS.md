# Развёртывание сервера на Windows (`alfanomy`)

Актуальная схема с 11.12.2026: Go-сервер и Caddy работают нативно на Windows.
Домен указывает на публичный IP сервера, TLS-сертификат Let's Encrypt выдаётся
через TLS-ALPN на 443.

```
Интернет → diag.alfanomy.ru → 193.106.94.12:443 (Caddy на Windows, LE TLS)
         → 127.0.0.1:44096 (diagnostic-server.exe)
```

Порт 80 на `193.106.94.12` занят другим сервисом (`sigservgui_v3`), поэтому
HTTP-01 и редирект с HTTP отключены. Клиенты должны обращаться по HTTPS;
Android-приложение так и делает. Caddy с домашнего сервера оставлен как
резервный путь (проксирует на Windows по Tailscale), но DNS на него больше не
указывает.

## Почему не Docker

Windows Server 2016 не поддерживает Linux-контейнеры: Docker Desktop на серверных
Windows не работает, Docker EE умеет только Windows-контейнеры, WSL отсутствует.
Поэтому используется нативный бинарник.

## Что где лежит

| Что | Путь / имя |
| --- | --- |
| Сервер | `C:\AlfaDiag\diagnostic-server.exe` |
| Конфиг | `C:\AlfaDiag\.env` (доступ: SYSTEM + Administrators) |
| Данные | `C:\AlfaDiag\data` (`accounts.json`, `llm_usage.jsonl`, сессии) |
| Ключ DeepSeek из админки | `C:\AlfaDiag\data\deepseek_key` |
| Лог | `C:\AlfaDiag\data\server.log` |
| Автозапуск | Планировщик задач, задача `AlfaDiag Server` |
| Порт | `44096`, firewall только для `100.64.0.0/10` (Tailscale) |
| Caddy | `C:\Caddy\caddy.exe`, конфиг `C:\Caddy\Caddyfile` |
| TLS-сертификаты | `C:\Caddy\data` (Let's Encrypt, автообновление) |
| APK для раздачи | `C:\Caddy\public\apk` (`/apk/*`) |
| Лог Caddy | `C:\Caddy\caddy.log` |
| Автозапуск Caddy | Планировщик задач, задача `AlfaDiag Caddy` |

Обе задачи запускаются от `SYSTEM` при старте, перезапуск при падении —
до 10 раз с интервалом 1 минута.

## HTTPS и раздача APK

Caddy слушает только `193.106.94.12:443`; сертификат получает через
**TLS-ALPN-01** (HTTP-01 отключён, потому что порт 80 занят). Сертификат
`diag.alfanomy.ru` действует до 15.02.2027, дальше Caddy обновит его
автоматически — при условии, что DNS указывает на `193.106.94.12`, а порт 443
открыт в firewall.

APK лежат в `C:\Caddy\public\apk`. После новой сборки их нужно скопировать туда
(например, по Tailscale через RDP, SMB или временный HTTP-сервер), иначе по
ссылке будет отдаваться старая версия.

## Сборка

```bash
cd server-go
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 \
  go build -trimpath -ldflags '-s -w' -o diagnostic-server.exe .
```

## Обновление

1. Собрать новый `diagnostic-server.exe`.
2. На сервере:
   ```powershell
   Stop-ScheduledTask -TaskName 'AlfaDiag Server'
   Copy-Item C:\AlfaDiag\diagnostic-server.exe C:\AlfaDiag\diagnostic-server.exe.bak -Force
   # скопировать новый exe в C:\AlfaDiag\diagnostic-server.exe
   Start-ScheduledTask -TaskName 'AlfaDiag Server'
   ```
3. Проверить: `curl https://diag.alfanomy.ru/health`.

`.env` при обновлении не трогать. После смены ключа/токена — перезапустить задачу.

## Проверка

```powershell
Get-ScheduledTask -TaskName 'AlfaDiag Server' | Select-Object State
Get-Process diagnostic-server
Get-Content C:\AlfaDiag\data\server.log -Tail 20
```

Снаружи: `https://diag.alfanomy.ru/health`, админка `/admin`.

## Откат на Docker (home-server)

Нужно вернуть DNS `diag.alfanomy.ru` на `95.165.100.77` (домашний IP) и
остановить задачу `AlfaDiag Caddy` на Windows. Затем:

```bash
docker update --restart=always server-go-diagnostic-server-1
docker start server-go-diagnostic-server-1
# в /home/gmpony/caddy/Caddyfile: reverse_proxy 127.0.0.1:44096
docker exec caddy-caddy-1 caddy reload --config /etc/caddy/Caddyfile --adapter caddyfile
```

Важно: данные, записанные на Windows после переезда, нужно скопировать обратно
в том `server-go_diagnostic_data`, иначе они потеряются. Также остановить задачу
`AlfaDiag Server`.

## Ограничения

- В DNS сейчас два A-адреса: `193.106.94.12` (Windows) и `95.165.100.77`
  (home-server, резервный прокси). Оба отдают рабочий HTTPS, но для
  предсказуемого обновления сертификата старый адрес лучше убрать.
- HTTP-порт 80 на `193.106.94.12` занят `sigservgui_v3`; редирект с HTTP
  не настроен, использовать только HTTPS.
- Резервное копирование `C:\AlfaDiag\data` не настроено автоматически.
- Tailscale-ключ узла истекает 19.03.2027 — отключить key expiry в админке Tailscale.
- Windows Server 2016 близок к окончанию расширенной поддержки (январь 2027).
