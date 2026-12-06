(function () {
  var KEY = 'bbcast-token';
  if (localStorage.getItem(KEY)) {
    location.replace('/');
    return;
  }
  var form = document.getElementById('form');
  var err = document.getElementById('err');
  var btn = document.getElementById('submit');

  form.addEventListener('submit', function (e) {
    e.preventDefault();
    err.textContent = '';
    btn.disabled = true;
    var body = {
      username: document.getElementById('username').value.trim(),
      password: document.getElementById('password').value
    };
    fetch('/api/login', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body)
    }).then(function (r) {
      return r.json().then(function (data) { return { ok: r.ok, data: data }; });
    }).then(function (res) {
      if (!res.ok || !res.data.token) {
        throw new Error(res.data.reason || '登录失败');
      }
      localStorage.setItem(KEY, res.data.token);
      if (res.data.tenantId) localStorage.setItem('bbcast-tenant', res.data.tenantId);
      location.replace('/');
    }).catch(function (e) {
      err.textContent = e.message || '登录失败';
      btn.disabled = false;
    });
  });
})();
