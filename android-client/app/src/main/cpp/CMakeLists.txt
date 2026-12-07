cmake_minimum_required(VERSION 3.22)
project(bbpinyin CXX)

# AOSP PinyinIME 引擎（Apache-2.0，见 pinyin/NOTICE），只替换了 JNI 外壳
file(GLOB PINYIN_SRC pinyin/share/*.cpp)
add_library(bbpinyin SHARED bb_pinyin.cpp ${PINYIN_SRC})
target_include_directories(bbpinyin PRIVATE pinyin/include stub)
target_compile_options(bbpinyin PRIVATE -Wno-everything)
target_link_libraries(bbpinyin log)
