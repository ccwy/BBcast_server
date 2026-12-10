import java.util.Properties

plugins {
    id("com.android.application")
}

// 签名密钥放在仓库外，侧载升级必须一直用同一把（见 README“签名密钥”）。
// 用 Gradle 属性 bbcast.keystore 指向 keystore.properties（写在 ~/.gradle/gradle.properties）；
// 没有设置时 Release 包不签名，别人拿到代码用 assembleDebug 构建
val keystore = providers.gradleProperty("bbcast.keystore").orNull?.let { path ->
    Properties().apply { file(path).inputStream().use { load(it) } }
}

android {
    namespace = "com.bbcast.tv"
    compileSdk = 36
    ndkVersion = "28.2.13676358"

    defaultConfig {
        applicationId = "com.bbcast.tv"
        minSdk = 23
        targetSdk = 35
        versionCode = 35
        versionName = "1.1.3"
        // 支持的 ABI：arm（armeabi-v7a / arm64-v8a）+ x86（x86 / x86_64，供模拟器/Intel 设备）
        ndk { abiFilters += listOf("armeabi-v7a", "arm64-v8a", "x86", "x86_64") }
        // 在线升级按顺序尝试的版本文件地址（逗号分隔：优先项目官网同源直链，失败回退 GitHub Releases）；本地测试用 -Pbbcast.updateUrl=… 覆盖
        val updateUrl = providers.gradleProperty("bbcast.updateUrl").orNull
            ?: "https://imbbbbb.github.io/bb-cast/dl/latest.json,https://github.com/imbbbbb/bb-cast/releases/latest/download/latest.json"
        buildConfigField("String", "UPDATE_URL", "\"$updateUrl\"")
        // 服务端默认地址与默认公钥（CA 证书 base64）。由 GitHub Actions Secrets 打包时注入：
        //   -Pbbcast.serverDomain="$SERVER_DOMAIN" -Pbbcast.serverPubKey="$SERVER_PUBKEY"
        // 未注入时为空（首次运行需在“接入电视”里手动填写地址）。
        // 去掉注入值里的换行/制表符：base64 常被折行，直接塞进 BuildConfig.java 会造成 "unclosed string literal"
        val serverDomain = (providers.gradleProperty("bbcast.serverDomain").orNull ?: "").trim().replace("\n", "").replace("\r", "").replace("\t", "")
        val serverPubkey = (providers.gradleProperty("bbcast.serverPubKey").orNull ?: "").trim().replace("\n", "").replace("\r", "").replace("\t", "")
        buildConfigField("String", "SERVER_DOMAIN", "\"$serverDomain\"")
        buildConfigField("String", "SERVER_PUBKEY", "\"$serverPubkey\"")
    }

    buildFeatures { buildConfig = true }

    // 按 ABI 分包：arm（armeabi-v7a/arm64-v8a）+ x86（x86/x86_64），并额外产出一个通用包（universal）
    splits {
        abi {
            isEnable = true
            reset()
            include("armeabi-v7a", "arm64-v8a", "x86", "x86_64")
            isUniversalApk = true
        }
    }

    if (keystore != null) {
        signingConfigs {
            create("release") {
                storeFile = file(keystore.getProperty("storeFile"))
                storePassword = keystore.getProperty("password")
                keyAlias = "bbcast"
                keyPassword = keystore.getProperty("password")
            }
        }
        buildTypes {
            release { signingConfig = signingConfigs.getByName("release") }
        }
    }

    externalNativeBuild {
        cmake { path = file("src/main/cpp/CMakeLists.txt") }
    }

    // 词库用文件描述符直接映射，不能被压缩
    androidResources { noCompress += "dat" }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
}

dependencies {
    implementation("com.squareup.okhttp3:okhttp:4.12.0")
    implementation("io.github.webrtc-sdk:android:125.6422.07") // WebRTC（P2P/UDP 音视频）
    implementation("org.jetbrains.kotlinx:kotlinx-coroutines-android:1.11.0")
    implementation("dev.mobile:dadb:2.0.0")
    implementation("com.google.zxing:core:3.5.4")
    implementation("org.bouncycastle:bcprov-jdk18on:1.78.1")
    testImplementation("junit:junit:4.13.2")
    // 安卓自带的 org.json 在 JVM 单元测试里是空壳，测试用真实实现
    testImplementation("org.json:json:20260814")
}
