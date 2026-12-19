# ytm-pulsar 0.7.8

Cast снова открывает сессию YouTube Lounge: колонка запрашивает секрет
экрана и передаёт его вместе с bind.
Пакет Станции один и только для колонки `plum` (Яндекс Станция Лайт 2).
Отдельных пакетов для остальных моделей нет.

## Изменения

- Cast запрашивает `generate_screen_id` с
  `enable_screen_id_secret_generation=true` и сохраняет `screenIdSecret`.
  Без этого секрета YouTube с середины декабря отвечает на `/bc/bind`
  HTTP 403 `Invalid or missing screen id secret`, и телефон не может
  управлять колонкой.
- Секрет уходит в каждый `bc/bind` и в `register_pairing_code`.
  Старый `screen_id` без секрета больше не используется: при следующем
  запуске выдаётся новая пара.
- Если bind всё же отвечает 403, сохранённые id и секрет сбрасываются.

В 0.7.7 уже вошли разбор tcl-плеера и полный `signatureTimestamp`.

## Проверки и ограничения

Go с проверкой гонок и vet, Python CLI/HTTP, JavaScript панели, Rust медиаслоя
и сборка пакетов проверяются CI. Сырые ответы с cookies, токенами и
подписанными URL в журналы не выводятся.

Основа пакета по-прежнему [ytm-alice](https://github.com/SPAWNRYS-ban/ytm-alice) 0.7.6.
Звук играет медиаплеер Pulsar.
Встроенный JavaScript решателя остаётся yt-dlp/ejs 0.8.0; разбор плеера
делает нативный Go-препроцессор по правилам 0.9.0.

## Обновление

Скачайте `ytm-alice-0.7.8-plum.yampkg`. Это пакет одной колонки, `plum`
(Яндекс Станция Лайт 2). Аккаунт, очередь и настройки сохраняются.

```sh
/data/yam/bin/ytm-alice daemon stop
yam install --yes ytm-alice-0.7.8-plum.yampkg
/data/yam/bin/ytm-alice daemon install
```

На Станции с ручной установкой в `/data/ytm-pulsar/bin` замените `ytm-alice`
и перезапустите сервис. `ytm-alice-resolver` в этом выпуске не менялся.
