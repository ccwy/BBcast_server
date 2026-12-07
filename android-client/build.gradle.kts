buildscript {
    dependencies {
        // AGP 自带的 Kotlin 是 2.2，读不了 Ktor 3.6 的元数据，升到 2.4
        classpath("org.jetbrains.kotlin:kotlin-gradle-plugin:2.4.21")
    }
}

plugins {
    id("com.android.application") version "9.5.1" apply false
}
