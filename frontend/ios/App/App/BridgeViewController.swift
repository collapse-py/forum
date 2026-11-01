import Capacitor

/// 註冊 app 內建的 NativeAuth 外掛。
///
/// Capacitor 8 的 SPM 模板不會自動掃描 app 目錄裡的 Swift 外掛；app 自製的外掛
/// 必須在 bridge 建立後手動註冊。`capacitorDidLoad()` 是官方提供的時機點，此時
/// `bridge` 與 `webView` 都已就緒。
@objc(BridgeViewController)
class BridgeViewController: CAPBridgeViewController {
    override func capacitorDidLoad() {
        bridge?.registerPluginInstance(NativeAuthPlugin())
    }
}
