# Установщик Архикона для Windows x64. Сборка — setup/build.ps1 (её вызывает CI).
#
# Архитектура (docs/installer.md §5): мастер — оболочка над archikon.ps1.
# Логика учёток, прав и службы живёт в deploy/windows/archikon.ps1; мастер её вызывает.
# Полезная нагрузка (archikond.exe + archikon.ps1) зашивается в exe как RCDATA и
# распаковывается при установке — один файл к заказчику.
cmake_minimum_required(VERSION 3.20)
# Статический CRT (/MT): динамический UCRT (ucrtbase.dll, vcruntime140.dll, msvcp140.dll)
# есть по умолчанию только на Windows 10+. На Windows Server 2016 его нет — exe падает
# STATUS_DLL_NOT_FOUND (0xC0000135) ещё до main. Один статически-скомпилированный exe
# заказчику — без требования VC++ redistributable.
set(CMAKE_MSVC_RUNTIME_LIBRARY "MultiThreaded$<$<CONFIG:Debug>:Debug>")
file(STRINGS "${CMAKE_CURRENT_SOURCE_DIR}/../VERSION" ARCHIKON_PRODUCT_VERSION LIMIT_COUNT 1)
project(ArchikonSetup VERSION ${ARCHIKON_PRODUCT_VERSION} LANGUAGES CXX)
set_property(DIRECTORY APPEND PROPERTY CMAKE_CONFIGURE_DEPENDS "${CMAKE_CURRENT_SOURCE_DIR}/../VERSION")

if(NOT WIN32 OR NOT CMAKE_SIZEOF_VOID_P EQUAL 8)
  message(FATAL_ERROR "Установщик — только Windows x64")
endif()

set(PAYLOAD_DIR "" CACHE PATH "Файлы для установки: archikond.exe, archikon.ps1")
if(NOT EXISTS "${PAYLOAD_DIR}/archikond.exe")
  message(FATAL_ERROR "Нет полезной нагрузки (PAYLOAD_DIR=${PAYLOAD_DIR}): соберите через setup/build.ps1")
endif()
if(NOT EXISTS "${PAYLOAD_DIR}/archikon.ps1")
  message(FATAL_ERROR "Нет archikon.ps1 (PAYLOAD_DIR=${PAYLOAD_DIR})")
endif()

set(CMAKE_CXX_STANDARD 17)
set(CMAKE_CXX_STANDARD_REQUIRED ON)

# Логика без окна: пути, извлечение нагрузки, вызов archikon.ps1, реестр.
add_library(setup_core STATIC
  src/paths.cpp
  src/install.cpp)
target_include_directories(setup_core PUBLIC src)
target_compile_definitions(setup_core PUBLIC ARCHIKON_VERSION="${PROJECT_VERSION}"
  UNICODE _UNICODE WIN32_LEAN_AND_MEAN NOMINMAX _CRT_SECURE_NO_WARNINGS)
target_compile_options(setup_core PUBLIC /utf-8 /EHsc /W3)
target_link_libraries(setup_core PUBLIC advapi32)

# Версия для VERSIONINFO: "0.1.0" → "0,1,0,0" (major,minor,patch,build).
string(REPLACE "." ";" _ver_list "${ARCHIKON_PRODUCT_VERSION}")
list(LENGTH _ver_list _ver_n)
while(_ver_n LESS 4)
  list(APPEND _ver_list 0)
  list(LENGTH _ver_list _ver_n)
endwhile()
list(JOIN _ver_list "," ARCHIKON_VER_COMMAS)
configure_file(src/setup.rc.in "${CMAKE_CURRENT_BINARY_DIR}/setup.rc" @ONLY)
add_executable(ArchikonSetup WIN32 src/main.cpp src/wizard.cpp "${CMAKE_CURRENT_BINARY_DIR}/setup.rc")
target_link_libraries(ArchikonSetup PRIVATE setup_core comctl32 shell32)
# Манифест: requireAdministrator — установка службы и запись в HKLM; Common Controls 6 — внешний вид.
target_link_options(ArchikonSetup PRIVATE
  "/MANIFESTUAC:level='requireAdministrator' uiAccess='false'"
  "/MANIFESTDEPENDENCY:type='win32' name='Microsoft.Windows.Common-Controls' version='6.0.0.0' processorArchitecture='*' publicKeyToken='6595b64144ccf1df' language='*'")

enable_testing()
add_executable(setup_unit tests/unit.cpp)
target_link_libraries(setup_unit PRIVATE setup_core)
add_test(NAME setup_unit COMMAND setup_unit)
