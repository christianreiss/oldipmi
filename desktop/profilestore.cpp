#include "profilestore.h"
#include "credentials.h"
#include <QDateTime>
#include <QDir>
#include <QFile>
#include <QFileInfo>
#include <QJsonArray>
#include <QJsonDocument>
#include <QJsonObject>
#include <QSaveFile>
#include <QScopeGuard>
#include <utility>
#include <QUuid>

static constexpr qsizetype MaxProfilesBytes = 1 << 20;

ProfileStore::ProfileStore(QString file, Credentials *credentials, QObject *parent)
    : QObject(parent), m_file(std::move(file)), m_credentials(credentials) {}

void ProfileStore::load() {
  QFile f(m_file);
  bool migrate = false;
  if (f.exists()) {
    if (!f.open(QIODevice::ReadOnly) || f.size() > MaxProfilesBytes) {
      m_readable = false;
    } else {
      auto doc = QJsonDocument::fromJson(f.readAll());
      if (doc.isArray()) {
        m_profiles = doc.array().toVariantList();
        // Preserve the old array format for rollback; never replace a backup.
        if (!QFile::exists(m_file + ".pre-profiles") && !f.copy(m_file + ".pre-profiles"))
          m_readable = false;
        migrate = true;
      } else if (doc.isObject() && doc["version"].toInt() == 1 && doc["profiles"].isArray()) {
        m_profiles = doc["profiles"].toArray().toVariantList();
      } else {
        m_readable = false;
      }
    }
  }
  if (!m_readable) {
    emit failed("Could not read or migrate profiles safely; the existing file was preserved.");
    return;
  }
  if (migrate)
    persist(m_profiles); // rewritten once in the current format
}

bool ProfileStore::persist(const QVariantList &profiles) {
  if (!m_readable) {
    emit failed("Profiles were not saved because the existing file could not be read safely.");
    return false;
  }
  // defaultsVersion is no longer read; it stops 0.3.0 and older from adding their presets again.
  const auto data = QJsonDocument(QJsonObject{{"version", 1}, {"defaultsVersion", 1},
                                              {"profiles", QJsonArray::fromVariantList(profiles)}})
                        .toJson();
  if (data.size() > MaxProfilesBytes) {
    emit failed("The profiles file would be too large to load. Remove unused profiles or shorten their fields.");
    return false;
  }
  QDir().mkpath(QFileInfo(m_file).absolutePath());
  QSaveFile f(m_file);
  if (!f.open(QIODevice::WriteOnly)) {
    emit failed("Could not save host profiles.");
    return false;
  }
  f.setPermissions(QFile::ReadOwner | QFile::WriteOwner);
  if (f.write(data) != data.size() || !f.commit()) {
    emit failed("Could not save host profiles.");
    return false;
  }
  return true;
}

QVariantMap ProfileStore::profile(const QString &id) const {
  for (const auto &v : m_profiles)
    if (v.toMap().value("id").toString() == id)
      return v.toMap();
  return {};
}

QVariantMap ProfileStore::save(const QVariantMap &p, const QString &password, bool remember,
                               Failure *failure) {
  if (failure)
    *failure = Failure::Profile;
  if (m_writing) {
    if (failure)
      *failure = Failure::Busy;
    emit failed("Another profile change is still being saved.");
    return {};
  }
  if (!m_readable) {
    emit failed("Cannot modify an unreadable profiles file.");
    return {};
  }
  QVariantMap clean, previous;
  // legacyTLS and allowPlainConsole of OldIPMI 0.7.0 and older are dropped:
  // every connection allows what they allowed.
  for (auto k : {"id", "name", "host", "username", "family", "http", "jnlpPath", "clientCert",
                 "clientKey", "consoleMode", "lastConnected"})
    if (p.contains(k))
      clean[k] = p[k];
  clean["host"] = clean.value("host").toString().trimmed();
  if (clean.value("host").toString().isEmpty()) {
    emit failed("Enter a BMC address before saving.");
    return {};
  }
  if (clean.value("id").toString().isEmpty())
    clean["id"] = QUuid::createUuid().toString(QUuid::WithoutBraces);
  auto profiles = m_profiles;
  int index = -1;
  for (int i = 0; i < profiles.size(); ++i)
    if (profiles[i].toMap().value("id") == clean["id"]) {
      index = i;
      previous = profiles[i].toMap();
      break;
    }
  clean["remember"] = remember;
  if (!clean.contains("lastConnected") && previous.contains("lastConnected"))
    clean["lastConnected"] = previous["lastConnected"];
  if (clean.value("name").toString().trimmed().isEmpty())
    clean["name"] = clean["host"];
  const bool replacePassword = remember && !password.isEmpty();
  const bool removePassword = !replacePassword && previous.value("remember").toBool() &&
                              (!remember || previous.value("host") != clean.value("host") ||
                               previous.value("username") != clean.value("username") ||
                               previous.value("family") != clean.value("family"));
  if (index >= 0)
    profiles[index] = clean;
  else
    profiles.append(clean);
  if (!commit(profiles, clean["id"].toString(), replacePassword ? password : QString(),
              removePassword, failure))
    return {};
  return clean;
}

QVariantMap ProfileStore::duplicate(const QString &id) {
  auto p = profile(id);
  if (p.isEmpty())
    return {};
  p.remove("id");
  p.remove("lastConnected");
  p["name"] = p.value("name").toString() + " (copy)";
  // The copy gets its own wallet entry; it starts without a saved password.
  return save(p, {}, false);
}

bool ProfileStore::remove(const QString &id, Failure *failure) {
  if (failure)
    *failure = Failure::Profile;
  if (m_writing) {
    if (failure)
      *failure = Failure::Busy;
    emit failed("Another profile change is still being saved.");
    return false;
  }
  if (!m_readable) {
    emit failed("Cannot modify an unreadable profiles file.");
    return false;
  }
  auto profiles = m_profiles;
  for (int i = 0; i < profiles.size(); i++) {
    const auto p = profiles[i].toMap();
    if (p.value("id").toString() != id)
      continue;
    profiles.removeAt(i);
    return commit(profiles, id, {}, p.value("remember").toBool(), failure);
  }
  return false;
}

void ProfileStore::finishWrite() {
  m_writing = false;
  const auto stamps = std::exchange(m_pendingStamps, {});
  for (const auto &id : stamps)
    stamp(id);
}

bool ProfileStore::commit(const QVariantList &profiles, const QString &id, const QString &password,
                          bool removePassword, Failure *failure) {
  m_writing = true;
  const auto finish = qScopeGuard([this] { finishWrite(); });
  const bool walletChange = removePassword || !password.isEmpty();
  QString oldPassword;
  auto previous = Credentials::Entry::Missing;
  if (walletChange) {
    previous = m_credentials->snapshot(id, oldPassword);
    if (previous == Credentials::Entry::Unavailable ||
        (removePassword ? !m_credentials->remove(id) : !m_credentials->write(id, password))) {
      if (failure)
        *failure = Failure::Wallet;
      emit failed("KWallet is unavailable or could not change the saved password.");
      return false;
    }
  }
  if (!persist(profiles)) {
    if (walletChange) {
      const bool restored = previous == Credentials::Entry::Present
                                ? m_credentials->write(id, oldPassword)
                                : m_credentials->remove(id);
      if (!restored) {
        if (failure)
          *failure = Failure::Partial;
        emit failed("Profiles were not saved and the previous KWallet state could not be restored.");
      }
    }
    return false;
  }
  m_profiles = profiles;
  emit profilesChanged();
  return true;
}

QString ProfileStore::savedPassword(const QVariantMap &p) const {
  QString password;
  for (const auto &v : m_profiles) {
    auto saved = v.toMap();
    if (saved.value("id") == p.value("id") && saved.value("host") == p.value("host") &&
        saved.value("username") == p.value("username") &&
        saved.value("family") == p.value("family")) {
      if (!m_credentials->read(p.value("id").toString(), password))
        password.clear();
      break;
    }
  }
  return password;
}

void ProfileStore::stamp(const QString &id) {
  if (m_writing) {
    m_pendingStamps.insert(id);
    return;
  }
  auto profiles = m_profiles;
  for (auto &v : profiles) {
    auto p = v.toMap();
    if (p.value("id").toString() != id)
      continue;
    p["lastConnected"] = QDateTime::currentDateTimeUtc().toString(Qt::ISODate);
    v = p;
    if (persist(profiles)) {
      m_profiles = profiles;
      emit profilesChanged();
    }
    return;
  }
}
