# Amby Android TV

独立的 Android TV 客户端，设计见 [docs/design/androidtv-app.md](../../docs/design/androidtv-app.md)。
与 `apps/android`（手机版）不共享代码。

## 构建

需要 JDK 17+（Android Studio 自带的 JBR 即可）与 Android SDK（`local.properties` 里写 `sdk.dir`）。

```bash
cd apps/android-tv
./gradlew :core:network:test :core:session:testDebugUnitTest :app:lintDebug :app:assembleDebug
```

## 接口层

`core/model`、`core/network` 下的 `generated/`（实际位于共用的 `apps/android-core`）已随旧 Python
服务端移除而冻结，勿手改。后端改了 TV 用到的接口后，需对照 `server/contracts/openapi.json` 手工同步
生成物。

## 端到端验收

原隔离测试服务器夹具（`tests/fixture/fixture.py`）已随旧 Python 服务端移除。端到端验收请连接自备的
测试服务器（全新数据库 + 测试片），下面的调试参数与账号按你的测试环境替换：

模拟器（`Android_TV_API_34`）里用调试参数直达登录、播放（只认 debug 包）：

```bash
adb install -r app/build/outputs/apk/debug/app-debug.apk
adb shell am start -n io.amby.androidtv/.MainActivity \
  --es mc_server http://10.0.2.2:8810 --es mc_user admin --es mc_pass mclaw-atv-2026 --el mc_play 1
adb shell input keyevent KEYCODE_DPAD_CENTER   # 遥控器按键
adb exec-out screencap -p > shot.png
```

播放页日志 `adb logcat | grep " Playback"` 会打出每次起播的档位与路径（原文件直连 / 服务端 HLS）。
