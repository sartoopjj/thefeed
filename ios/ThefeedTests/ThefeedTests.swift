import XCTest
import Mobile
import UIKit

final class ThefeedTests: XCTestCase {
    @MainActor
    func testAppLaunchesWithWindowScene() throws {
        let scene = try XCTUnwrap(UIApplication.shared.connectedScenes
            .compactMap { $0 as? UIWindowScene }.first)
        let delegate = try XCTUnwrap(scene.delegate as? UIWindowSceneDelegate)
        let window = try XCTUnwrap(delegate.window ?? nil)
        XCTAssertTrue(window.windowScene === scene)
        XCTAssertNotNil(window.rootViewController)
    }

    func testRejectsEmptyDir() {
        var err: NSError?
        let s = MobileNewServer("", 0, &err)
        XCTAssertNil(s)
        XCTAssertNotNil(err)
    }

    func testServeAndStop() throws {
        let dir = FileManager.default.temporaryDirectory
            .appendingPathComponent("thefeed-test-\(UUID().uuidString)")
        try FileManager.default.createDirectory(
            at: dir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: dir) }

        var err: NSError?
        guard let server = MobileNewServer(dir.path, 0, &err) else {
            XCTFail("start failed: \(err?.localizedDescription ?? "?")")
            return
        }
        defer { server.stop() }
        XCTAssertGreaterThan(server.port(), 0)

        let url = URL(string: "http://127.0.0.1:\(server.port())/api/status")!
        let session = URLSession(configuration: .ephemeral)
        defer { session.invalidateAndCancel() }
        let credentials = Data("thefeed:\(server.password())".utf8).base64EncodedString()
        for authenticated in [false, true] {
            var request = URLRequest(url: url, timeoutInterval: 8)
            if authenticated {
                request.setValue("Basic \(credentials)", forHTTPHeaderField: "Authorization")
            }
            let exp = expectation(description: "status authenticated=\(authenticated)")
            session.dataTask(with: request) { _, response, error in
                defer { exp.fulfill() }
                XCTAssertNil(error)
                XCTAssertEqual((response as? HTTPURLResponse)?.statusCode, authenticated ? 200 : 401)
            }.resume()
            wait(for: [exp], timeout: 10)
        }
    }
}
