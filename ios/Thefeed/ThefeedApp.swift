import SwiftUI
import UIKit
import WebKit

@main
final class AppDelegate: UIResponder, UIApplicationDelegate {
    func application(
        _ application: UIApplication,
        didFinishLaunchingWithOptions launchOptions: [UIApplication.LaunchOptionsKey: Any]?
    ) -> Bool {
        // One-time cache flush on app update. The pinned localhost port keeps the
        // WebView's asset URLs stable, so across an app update it could serve a
        // STALE cached bundle (old JS vs. the new index.html) — the mismatch that
        // left a blank screen. Drop the HTTP cache once per version change; normal
        // caching resumes afterward (media stays cached). This touches only the
        // HTTP cache, NOT localStorage (settings/lang/saved port).
        let appVersion = (Bundle.main.infoDictionary?["CFBundleVersion"] as? String) ?? ""
        if UserDefaults.standard.string(forKey: "webCacheVersion") != appVersion {
            let httpCacheTypes: Set<String> = [WKWebsiteDataTypeDiskCache, WKWebsiteDataTypeMemoryCache]
            // Mark done only AFTER the clear actually completes, so a kill mid-clear
            // retries on the next launch instead of skipping it forever.
            WKWebsiteDataStore.default().removeData(
                ofTypes: httpCacheTypes, modifiedSince: Date(timeIntervalSince1970: 0)
            ) {
                UserDefaults.standard.set(appVersion, forKey: "webCacheVersion")
            }
        }

        return true
    }
}

// UIKit creates this delegate from UIApplicationSceneManifest. A scene may
// reconnect while the process and its authenticated loopback server survive.
final class SceneDelegate: UIResponder, UIWindowSceneDelegate {
    private static let server = ServerController()
    var window: UIWindow?

    func scene(_ scene: UIScene, willConnectTo session: UISceneSession,
               options connectionOptions: UIScene.ConnectionOptions) {
        guard let windowScene = scene as? UIWindowScene else { return }
        let root = ContentView().environmentObject(Self.server)
        let win = UIWindow(windowScene: windowScene)
        win.rootViewController = UIHostingController(rootView: root)
        window = win
        win.makeKeyAndVisible()
        Self.server.start()
    }

    func sceneDidEnterBackground(_ scene: UIScene) {
        Self.server.beginBackgroundGrace()
    }

    func sceneWillEnterForeground(_ scene: UIScene) {
        Self.server.endBackgroundGrace()
    }
}
